// Package vcs syncs each project's pull requests, checks, reviews and release tags from its
// repository host into the store, for the Work view (architecture, "Work and VCS"). The server
// polls: it sits on a tailnet and takes no inbound webhooks. Requests are conditional (ETags)
// and respect the host's rate limit.
package vcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/conventional"
	"github.com/sunamity/pitlane/internal/store"
)

// Provider reads one repository. GitHub is the only provider today; another host (e.g. GitLab)
// implements the same and is picked by vcs.provider.
type Provider interface {
	// PullRequests lists the open pull requests, or those closed since `since`; truncated says
	// that more exist than it reads.
	PullRequests(ctx context.Context, open bool, since time.Time) (prs []api.PullRequest, truncated bool, err error)
	PullRequest(ctx context.Context, number int) (api.PullRequest, error)
	Review(ctx context.Context, pr api.PullRequest) (string, error)
	Checks(ctx context.Context, sha string) (api.Checks, error)
	Tags(ctx context.Context) ([]string, error)
	Compare(ctx context.Context, base, head string) (Comparison, error)
	// Contains reports whether tag contains commit (tag...commit is behind or identical).
	Contains(ctx context.Context, tag, commit string) (bool, error)
	Commits(ctx context.Context, branch string) ([]api.Change, error)
	Probe(ctx context.Context, ref string) Probe
}

var _ Provider = (*GitHub)(nil)

// Store is what the sync needs of the server's store.
type Store interface {
	Projects(ctx context.Context, org string) ([]api.Project, error)
	PullRequests(ctx context.Context, org, project, repo string) ([]api.PullRequest, error)
	PutWork(ctx context.Context, org, project, repo string, u store.WorkUpdate) error
}

// Options configure a Syncer.
type Options struct {
	// TokenFile holds the GitHub token (serve.yaml github_token_file). It is read at every sync,
	// so a rotated token is picked up without a restart. Empty: not connected.
	TokenFile string
	APIURL    string       // default DefaultGitHubAPI
	HTTP      *http.Client // default: a client with a 20 s timeout
	Now       func() time.Time
	Logger    *slog.Logger
	// Polling: open pull requests every OpenEvery (default 60 s), closed ones and the release
	// every ClosedEvery (default 5 min); the loop wakes every Tick (default 5 s) to see what is due.
	OpenEvery, ClosedEvery, Tick time.Duration
	// Deadline bounds one project's sync (default 2 min); a sync past it fails and backs off.
	Deadline time.Duration
}

// Syncer polls every project with vcs and writes what it reads to the store.
type Syncer struct {
	o       Options
	st      Store
	limiter *Limiter
	kick    chan struct{}

	mu       sync.Mutex
	projects map[string]*project // by name
}

// project is the sync state of one project.
type project struct {
	repo, token string
	provider    Provider
	status      api.VCSStatus
	nextOpen    time.Time // when open pull requests are due
	nextClosed  time.Time // when closed ones and the release are due
	lastTry     time.Time
	lastFull    time.Time // the last successful full sync
	failures    int
	reviews     map[int]review // open pull requests by number: the decision at an updated_at
	// notIn holds the merge commits the latest tag (checkedTag) does not contain; it starts
	// afresh when a new tag appears.
	checkedTag string
	notIn      map[string]bool
}

type review struct {
	at       time.Time
	decision string
}

// kickAfter is how long after a sync attempt a view of the Work page asks for another.
const kickAfter = 15 * time.Second

// Limits of one sync.
const (
	maxComparesPerSync = 30 // merged pull requests checked against a new tag
	maxVanishedPerSync = 20 // stored open pull requests missing from the open list, read one by one
	maxBackoff         = 5 * time.Minute
	firstBackoff       = 5 * time.Second
)

// New returns a Syncer over st.
func New(st Store, o Options) *Syncer {
	o.APIURL = cmp.Or(strings.TrimSuffix(o.APIURL, "/"), DefaultGitHubAPI)
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	o.OpenEvery = cmp.Or(o.OpenEvery, time.Minute)
	o.ClosedEvery = cmp.Or(o.ClosedEvery, 5*time.Minute)
	o.Tick = cmp.Or(o.Tick, 5*time.Second)
	o.Deadline = cmp.Or(o.Deadline, 2*time.Minute)
	return &Syncer{o: o, st: st, limiter: &Limiter{}, kick: make(chan struct{}, 1), projects: map[string]*project{}}
}

// Run syncs what is due until ctx ends: at once, then every Tick or when kicked.
func (s *Syncer) Run(ctx context.Context) {
	t := time.NewTicker(s.o.Tick)
	defer t.Stop()
	for {
		s.syncDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kick:
		}
	}
}

// Kick asks for a sync of a project's open pull requests soon, and of its closed ones and
// release too when those are older than OpenEvery, unless a sync was tried within kickAfter or
// the rate limit holds requests back. The Work view kicks when it is read, so what people look
// at is at most a minute old; with ETags, a sync that finds nothing new costs no rate limit.
func (s *Syncer) Kick(name string) {
	s.mu.Lock()
	p := s.projects[name]
	now := s.o.Now()
	if p == nil || now.Sub(p.lastTry) < kickAfter || p.status.RateLimitedUntil != nil && now.Before(*p.status.RateLimitedUntil) {
		s.mu.Unlock()
		return
	}
	p.nextOpen = time.Time{}
	if now.Sub(p.lastFull) >= s.o.OpenEvery {
		p.nextClosed = time.Time{}
	}
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Syncer) syncDue(ctx context.Context) {
	projects, err := s.st.Projects(ctx, api.DefaultOrg)
	if err != nil {
		if ctx.Err() == nil {
			s.o.Logger.Error("vcs sync: listing projects", "err", err)
		}
		return
	}
	// Forget projects that were deleted or lost their vcs.
	synced := map[string]bool{}
	for _, p := range projects {
		synced[p.Name] = p.Spec.VCS != nil
	}
	s.mu.Lock()
	maps.DeleteFunc(s.projects, func(name string, _ *project) bool { return !synced[name] })
	s.mu.Unlock()
	for _, p := range projects {
		if ctx.Err() != nil {
			return
		}
		if p.Spec.VCS == nil {
			continue
		}
		now := s.o.Now()
		st := s.state(p)
		s.mu.Lock()
		dueOpen, dueClosed := !now.Before(st.nextOpen), !now.Before(st.nextClosed)
		s.mu.Unlock()
		if dueOpen || dueClosed {
			s.sync(ctx, p, dueClosed)
		}
	}
}

// state returns the project's sync state, starting afresh when its repo changed.
func (s *Syncer) state(p api.Project) *project {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.projects[p.Name]
	if st == nil || st.repo != p.Spec.VCS.Repo {
		st = &project{repo: p.Spec.VCS.Repo, reviews: map[int]review{}, notIn: map[string]bool{}}
		s.projects[p.Name] = st
	}
	return st
}

// errNoTokenFile is the status of a server with no github_token_file.
var errNoTokenFile = errors.New("no github_token_file in serve.yaml")

// token reads the token file (ReadTokenFile).
func (s *Syncer) token() (string, error) {
	if s.o.TokenFile == "" {
		return "", errNoTokenFile
	}
	return ReadTokenFile(s.o.TokenFile, "github_token_file")
}

// ReadTokenFile reads a token from path, the serve.yaml setting named setting. It refuses a file
// that others may read or that another user owns (checkTokenFile). Its errors never carry the
// content, nor the path: the sync status reaches read callers.
func ReadTokenFile(path, setting string) (string, error) {
	// The *os.PathError of these names the file; its inner error does not.
	unreadable := func(err error) error { return fmt.Errorf("cannot read %s: %v", setting, errors.Unwrap(err)) }
	f, err := os.Open(path)
	if err != nil {
		return "", unreadable(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", unreadable(err)
	}
	if err := checkTokenFile(fi, setting); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return "", unreadable(err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("%s is empty", setting)
	}
	return tok, nil
}

// providerFor returns the project's provider for token, new when the token changed.
func (s *Syncer) providerFor(st *project, spec api.VCSSpec, token string) Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.provider == nil || st.token != token {
		st.provider = NewGitHub(s.o.APIURL, spec.Repo, token, s.o.HTTP, s.limiter, s.o.Now)
		st.token = token
	}
	return st.provider
}

// OnBranch reports whether commit is on branch (branch...commit is behind or identical) in the
// project's repository, asked now with the server's token.
func (s *Syncer) OnBranch(ctx context.Context, p api.Project, branch, commit string) (bool, error) {
	if p.Spec.VCS == nil {
		return false, fmt.Errorf("project %s has no vcs", p.Name)
	}
	token, err := s.token()
	if err != nil {
		return false, err
	}
	return s.providerFor(s.state(p), *p.Spec.VCS, token).Contains(ctx, branch, commit)
}

// BranchCommits lists the newest commits on branch (one page of 100 from the host), newest
// first: one request answers "is it on the branch" for each of them. A commit older than the
// page is not in it; ask OnBranch for that.
func (s *Syncer) BranchCommits(ctx context.Context, p api.Project, branch string) ([]string, error) {
	if p.Spec.VCS == nil {
		return nil, fmt.Errorf("project %s has no vcs", p.Name)
	}
	token, err := s.token()
	if err != nil {
		return nil, err
	}
	cs, err := s.providerFor(s.state(p), *p.Spec.VCS, token).Commits(ctx, branch)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(cs))
	for i, c := range cs { // Commits is oldest first
		out[len(cs)-1-i] = c.SHA
	}
	return out, nil
}

// SyncNow syncs one project fully (open and closed pull requests and the release) now.
func (s *Syncer) SyncNow(ctx context.Context, p api.Project) error {
	if p.Spec.VCS == nil {
		return fmt.Errorf("project %s has no vcs", p.Name)
	}
	return s.sync(ctx, p, true)
}

// sync reads the project's open pull requests, and with full its closed ones and its release,
// and stores them. It records the outcome in the project's status and schedules the next sync.
func (s *Syncer) sync(ctx context.Context, p api.Project, full bool) error {
	st := s.state(p)
	now := s.o.Now()
	s.mu.Lock()
	st.lastTry = now
	s.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, s.o.Deadline)
	err := s.syncOnce(sctx, p, st, full)
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	var rl *RateLimitError
	st.status.RateLimitedUntil = nil
	switch {
	case err == nil:
		st.failures = 0
		st.status.Connected, st.status.Detail = true, ""
		t := s.o.Now()
		st.status.SyncedAt = &t
		st.nextOpen = now.Add(s.o.OpenEvery)
		if full {
			st.nextClosed, st.lastFull = now.Add(s.o.ClosedEvery), now
		}
	case ctx.Err() != nil: // shutting down
		return err
	case errors.As(err, &rl):
		// Not a failure: wait for the reset, then carry on where the schedule was.
		until := rl.Until
		st.status.RateLimitedUntil = &until
		st.status.Detail = "rate limited until " + until.UTC().Format(time.RFC3339)
		st.nextOpen = maxTime(st.nextOpen, until)
		st.nextClosed = maxTime(st.nextClosed, until)
	default:
		st.failures++
		st.status.Connected = false
		st.status.Detail = err.Error()
		back := min(firstBackoff<<min(st.failures-1, 10), maxBackoff)
		st.nextOpen = now.Add(back)
		st.nextClosed = maxTime(st.nextClosed, st.nextOpen)
		if !errors.Is(err, errNoTokenFile) {
			s.o.Logger.Warn("vcs sync failed", "project", p.Name, "repo", p.Spec.VCS.Repo, "err", err, "retry_in", back)
		}
	}
	return err
}

// missing reports whether the host answered that a ref or commit does not exist: 404, or 409
// for an empty repository, or 422 for a comparison it cannot make.
func missing(err error) bool {
	return isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusConflict) || isStatus(err, http.StatusUnprocessableEntity)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (s *Syncer) syncOnce(ctx context.Context, p api.Project, st *project, full bool) error {
	spec := *p.Spec.VCS
	if err := ValidAPIURL(s.o.APIURL); err != nil {
		return fmt.Errorf("github_api_url: %w", err) // never send the token there
	}
	token, err := s.token()
	if err != nil {
		return err
	}
	gh := s.providerFor(st, spec, token)
	stored, err := s.st.PullRequests(ctx, api.DefaultOrg, p.Name, spec.Repo)
	if err != nil {
		return err
	}
	byNumber := map[int]api.PullRequest{}
	for _, pr := range stored {
		byNumber[pr.Number] = pr
	}

	// Rate limited halfway, what was read so far is stored all the same; the pull requests whose
	// details were not read keep what was stored of their checks and review.
	update, release, err := s.read(ctx, gh, st, spec, full, stored, byNumber)
	var rl *RateLimitError
	if err != nil && !errors.As(err, &rl) {
		return err
	}
	if perr := s.st.PutWork(ctx, api.DefaultOrg, p.Name, spec.Repo, store.WorkUpdate{PRs: update, Release: release, ApprovalLabel: spec.ApprovalLabel, DefaultBranch: spec.Branch()}); perr != nil {
		return perr
	}
	return err
}

// read reads what a sync stores: the open pull requests with their details, and with full the
// closed ones and the release; stored open pull requests missing from both lists are read one
// by one. On an error it returns what it read so far.
func (s *Syncer) read(ctx context.Context, gh Provider, st *project, spec api.VCSSpec, full bool, stored []api.PullRequest,
	byNumber map[int]api.PullRequest) (update []api.PullRequest, release *api.ReleaseState, err error) {
	open, truncated, err := gh.PullRequests(ctx, true, time.Time{})
	if err != nil {
		return nil, nil, err
	}
	statusesOnly := false
	seen := map[int]bool{}
	var limited error
	for i, pr := range open {
		seen[pr.Number] = true
		if limited == nil {
			var rl *RateLimitError
			if pr, err = s.details(ctx, gh, st, pr); errors.As(err, &rl) {
				limited = err
			} else if err != nil {
				return update, nil, err
			}
		}
		if limited != nil {
			old := byNumber[pr.Number]
			pr.Checks, pr.Review = old.Checks, old.Review
		}
		statusesOnly = statusesOnly || pr.Checks.StatusesOnly
		open[i] = pr // the release PR's checks come from here
		update = append(update, pr)
	}
	s.mu.Lock()
	maps.DeleteFunc(st.reviews, func(n int, _ review) bool { return !seen[n] })
	st.status.StatusesOnly = statusesOnly
	s.mu.Unlock()
	if limited != nil {
		return update, nil, limited
	}
	if full {
		closed, cut, err := gh.PullRequests(ctx, false, s.o.Now().Add(-store.WorkWindow))
		if err != nil {
			return update, nil, err
		}
		truncated = truncated || cut
		for _, pr := range closed {
			seen[pr.Number] = true
			if old, ok := byNumber[pr.Number]; ok {
				pr.Checks, pr.Review, pr.ReleasedIn = old.Checks, old.Review, old.ReleasedIn
			}
			update = append(update, pr)
		}
	}
	s.mu.Lock()
	if full || truncated {
		st.status.Truncated = truncated
	}
	s.mu.Unlock()
	// Stored open pull requests in neither list were closed or merged: read them one by one.
	vanished := 0
	for _, pr := range stored {
		if seen[pr.Number] || (pr.State != api.PROpen && pr.State != api.PRDraft) || vanished >= maxVanishedPerSync {
			continue
		}
		vanished++
		now, err := gh.PullRequest(ctx, pr.Number)
		switch {
		case isStatus(err, http.StatusNotFound):
			now, err = pr, nil
			now.State = api.PRClosed
			t := s.o.Now()
			now.ClosedAt = &t
		case err != nil:
			return update, nil, err
		}
		now.Checks, now.Review = pr.Checks, pr.Review
		update = append(update, now)
	}

	if full {
		rs, withMerged, err := s.release(ctx, gh, st, spec, open, update, stored)
		if err != nil {
			return update, nil, err
		}
		return withMerged, rs, nil
	}
	return update, nil, nil
}

// details adds an open pull request's review decision (read again only when it was updated)
// and the checks on its head commit.
func (s *Syncer) details(ctx context.Context, gh Provider, st *project, pr api.PullRequest) (api.PullRequest, error) {
	s.mu.Lock()
	r, ok := st.reviews[pr.Number]
	s.mu.Unlock()
	if !ok || !r.at.Equal(pr.UpdatedAt) {
		d, err := gh.Review(ctx, pr)
		if err != nil {
			return pr, err
		}
		r = review{at: pr.UpdatedAt, decision: d}
		s.mu.Lock()
		st.reviews[pr.Number] = r
		s.mu.Unlock()
	}
	pr.Review = r.decision
	c, err := gh.Checks(ctx, pr.HeadSHA)
	pr.Checks = c
	return pr, err
}

// release reads the latest release tag matching the pattern, the commits after it on the
// default branch and release-please's release PR. It adds the stored merged pull requests to
// update and marks those whose merge commit the latest tag contains as released in it: a merge
// commit on the default branch that is not among the commits after the tag is in it; when that
// list is capped (or not read, convention tags), the host compares tag...merge.
func (s *Syncer) release(ctx context.Context, gh Provider, st *project, spec api.VCSSpec, open, update, stored []api.PullRequest) (*api.ReleaseState, []api.PullRequest, error) {
	rs := &api.ReleaseState{}
	conv, pattern := spec.Convention(), spec.TagPattern()
	tags, err := gh.Tags(ctx)
	if err != nil {
		return nil, nil, err
	}
	latest := latestTag(tags, pattern)
	if latest != "" {
		rs.LatestTag = latest
		if v, ok := conventional.ParseVersion(latest); ok {
			rs.Current = v.String()
		}
	}
	if conv == api.ReleasePlease {
		rs.ReleasePR = releasePR(open, pattern)
	}
	listed := false // rs.Commits are all the commits after the latest tag
	if conv != api.ReleaseTags {
		// A default branch that does not exist yet (or an empty repository) has no commits
		// waiting; that is no reason to fail the sync.
		if latest != "" {
			c, err := gh.Compare(ctx, latest, spec.Branch())
			if err != nil && !missing(err) {
				return nil, nil, err
			}
			rs.Commits, rs.Capped = c.Commits, c.Total > len(c.Commits)
			listed = err == nil && !rs.Capped
		} else {
			if rs.Commits, err = gh.Commits(ctx, spec.Branch()); err != nil && !missing(err) {
				return nil, nil, err
			}
			rs.Capped = len(rs.Commits) >= 100
		}
		if len(rs.Commits) > api.ReleaseCommitsMax {
			rs.Commits, rs.Capped = rs.Commits[len(rs.Commits)-api.ReleaseCommitsMax:], true
		}
	}
	if latest == "" {
		return rs, update, nil
	}

	// Merged pull requests not yet released: does the latest tag contain the merge commit?
	have := map[int]bool{}
	for _, pr := range update {
		have[pr.Number] = true
	}
	for _, pr := range stored {
		if !have[pr.Number] && pr.State == api.PRMerged {
			update = append(update, pr)
		}
	}
	after := map[string]bool{}
	for _, c := range rs.Commits {
		after[c.SHA] = true
	}
	s.mu.Lock()
	if st.checkedTag != latest {
		st.checkedTag, st.notIn = latest, map[string]bool{}
	}
	s.mu.Unlock()
	compares := 0
	for i := range update {
		pr := &update[i]
		if pr.State != api.PRMerged || pr.ReleasedIn != "" || pr.MergeSHA == "" || !spec.Tracks(*pr) {
			continue
		}
		s.mu.Lock()
		checked := st.notIn[pr.MergeSHA]
		s.mu.Unlock()
		in := false
		switch {
		case checked:
			continue
		case listed:
			in = !after[pr.MergeSHA]
		case compares >= maxComparesPerSync:
			continue
		default:
			compares++
			if in, err = gh.Contains(ctx, latest, pr.MergeSHA); err != nil && !missing(err) {
				return nil, nil, err
			}
		}
		if in {
			pr.ReleasedIn = latest
		} else {
			s.mu.Lock()
			st.notIn[pr.MergeSHA] = true
			s.mu.Unlock()
		}
	}
	return rs, update, nil
}
