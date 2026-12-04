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
	"log/slog"
	"net/http"
	"os"
	"slices"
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
	// PullRequests lists the open pull requests, or those closed since `since`.
	PullRequests(ctx context.Context, open bool, since time.Time) ([]api.PullRequest, error)
	PullRequest(ctx context.Context, number int) (api.PullRequest, error)
	Review(ctx context.Context, pr api.PullRequest) (string, error)
	Checks(ctx context.Context, sha string) (api.Checks, error)
	Tags(ctx context.Context) ([]Tag, error)
	Compare(ctx context.Context, base, head string) (Comparison, error)
	Commits(ctx context.Context, branch string) ([]api.Change, error)
	Probe(ctx context.Context, ref string) Probe
}

var _ Provider = (*GitHub)(nil)

// Store is what the sync needs of the server's store.
type Store interface {
	Projects(ctx context.Context, org string) ([]api.Project, error)
	PullRequests(ctx context.Context, org, project, repo string) ([]api.PullRequest, error)
	PutWork(ctx context.Context, org, project, repo string, u store.WorkUpdate) (bool, error)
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
	failures    int
	reviews     map[int]review    // by number: the decision at an updated_at
	checkedTag  map[string]string // merge commit -> the latest tag that did not contain it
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

// Kick asks for a full sync of a project soon (open and closed pull requests, the release),
// unless one was tried within kickAfter or the rate limit holds requests back. The Work view
// kicks when it is read, so what people look at is at most seconds old; with ETags, a sync that
// finds nothing new costs no rate limit.
func (s *Syncer) Kick(name string) {
	s.mu.Lock()
	p := s.projects[name]
	now := s.o.Now()
	if p == nil || now.Sub(p.lastTry) < kickAfter || p.status.RateLimitedUntil != nil && now.Before(*p.status.RateLimitedUntil) {
		s.mu.Unlock()
		return
	}
	p.nextOpen, p.nextClosed = time.Time{}, time.Time{}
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
		st = &project{repo: p.Spec.VCS.Repo, reviews: map[int]review{}, checkedTag: map[string]string{}}
		s.projects[p.Name] = st
	}
	return st
}

// errNoTokenFile is the status of a server with no github_token_file.
var errNoTokenFile = errors.New("no github_token_file in serve.yaml")

// token reads the token file; the error never carries its content.
func (s *Syncer) token() (string, error) {
	if s.o.TokenFile == "" {
		return "", errNoTokenFile
	}
	b, err := os.ReadFile(s.o.TokenFile)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			return "", fmt.Errorf("cannot read github_token_file %s: %v", s.o.TokenFile, pe.Err)
		}
		return "", fmt.Errorf("cannot read github_token_file %s", s.o.TokenFile)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("github_token_file %s is empty", s.o.TokenFile)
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
	err := s.syncOnce(ctx, p, st, full)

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
			st.nextClosed = now.Add(s.o.ClosedEvery)
		}
	case ctx.Err() != nil:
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

	open, err := gh.PullRequests(ctx, true, time.Time{})
	if err != nil {
		return err
	}
	statusesOnly := false
	var update []api.PullRequest
	seen := map[int]bool{}
	for _, pr := range open {
		seen[pr.Number] = true
		if pr, err = s.details(ctx, gh, st, pr); err != nil {
			return err
		}
		statusesOnly = statusesOnly || pr.Checks.StatusesOnly
		update = append(update, pr)
	}
	// Stored open pull requests missing from the list were closed or merged: read them.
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
			return err
		}
		now.Checks, now.Review = pr.Checks, pr.Review
		update = append(update, now)
	}

	var release *api.ReleaseState
	if full {
		since := s.o.Now().Add(-store.WorkWindow)
		closed, err := gh.PullRequests(ctx, false, since)
		if err != nil {
			return err
		}
		for _, pr := range closed {
			if old, ok := byNumber[pr.Number]; ok {
				pr.Checks, pr.Review, pr.ReleasedIn = old.Checks, old.Review, old.ReleasedIn
			}
			update = append(update, pr)
		}
		if release, update, err = s.release(ctx, gh, st, spec, open, update, stored); err != nil {
			return err
		}
	}
	s.mu.Lock()
	st.status.StatusesOnly = statusesOnly
	s.mu.Unlock()
	_, err = s.st.PutWork(ctx, api.DefaultOrg, p.Name, spec.Repo, store.WorkUpdate{PRs: update, Release: release})
	return err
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
// update and marks those whose merge commit the latest tag contains as released in it.
func (s *Syncer) release(ctx context.Context, gh Provider, st *project, spec api.VCSSpec, open, update, stored []api.PullRequest) (*api.ReleaseState, []api.PullRequest, error) {
	rs := &api.ReleaseState{Convention: spec.Convention(), TagPattern: spec.TagPattern()}
	tags, err := gh.Tags(ctx)
	if err != nil {
		return nil, nil, err
	}
	latest := latestTag(tags, rs.TagPattern)
	if latest != nil {
		rs.LatestTag = latest.Name
		if v, ok := conventional.ParseVersion(latest.Name); ok {
			rs.Current = v.String()
		}
	}
	if rs.Convention == api.ReleasePlease {
		rs.ReleasePR = releasePR(open, rs.TagPattern)
	}
	if rs.Convention != api.ReleaseTags {
		// A default branch that does not exist yet (or an empty repository) has no commits
		// waiting; that is no reason to fail the sync.
		if latest != nil {
			c, err := gh.Compare(ctx, latest.Name, spec.Branch())
			if err != nil && !missing(err) {
				return nil, nil, err
			}
			rs.Commits, rs.Capped = c.Commits, c.Total > len(c.Commits)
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
	if latest == nil {
		return rs, update, nil
	}

	// Merged pull requests not yet released: does the latest tag contain the merge commit?
	idx := map[int]int{}
	for i, pr := range update {
		idx[pr.Number] = i
	}
	for _, pr := range stored {
		if _, ok := idx[pr.Number]; !ok && pr.State == api.PRMerged {
			idx[pr.Number] = len(update)
			update = append(update, pr)
		}
	}
	compares := 0
	for i := range update {
		pr := &update[i]
		if pr.State != api.PRMerged || pr.ReleasedIn != "" || pr.MergeSHA == "" || pr.BaseRef != spec.Branch() {
			continue
		}
		s.mu.Lock()
		checked := st.checkedTag[pr.MergeSHA] == latest.Name
		s.mu.Unlock()
		if checked || compares >= maxComparesPerSync {
			continue
		}
		compares++
		c, err := gh.Compare(ctx, latest.Name, pr.MergeSHA)
		if err != nil && !missing(err) {
			return nil, nil, err
		}
		// The merge commit is in the tag when the tag is behind it or the same commit.
		if c.Status == "behind" || c.Status == "identical" {
			pr.ReleasedIn = latest.Name
		} else {
			s.mu.Lock()
			st.checkedTag[pr.MergeSHA] = latest.Name
			s.mu.Unlock()
		}
	}
	return rs, update, nil
}

// latestTag is the highest version among the tags matching pattern; when none has a version,
// the first matching one (the host lists the newest first).
func latestTag(tags []Tag, pattern string) *Tag {
	var best *Tag
	var bestV conventional.Version
	bestOK := false
	for i := range tags {
		t := &tags[i]
		if !store.TagMatches(pattern, t.Name) {
			continue
		}
		v, ok := conventional.ParseVersion(t.Name)
		switch {
		case best == nil, ok && !bestOK, ok && conventional.Compare(v, bestV) > 0:
			best, bestV, bestOK = t, v, ok
		}
	}
	return best
}

// releasePRLabel and releasePRBranch mark release-please's release pull request.
const (
	releasePRLabel  = "autorelease: pending"
	releasePRBranch = "release-please--"
)

// releasePR finds release-please's open release pull request. With several (a monorepo), it
// prefers the one of the component the tag pattern names (pattern "web-v*": component web).
func releasePR(open []api.PullRequest, pattern string) *api.ReleasePR {
	component := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(pattern, "*"), "v"), "-")
	var found []api.PullRequest
	for _, pr := range open {
		if slices.Contains(pr.Labels, releasePRLabel) || strings.HasPrefix(pr.HeadRef, releasePRBranch) {
			found = append(found, pr)
		}
	}
	if len(found) == 0 {
		return nil
	}
	pick := found[0]
	if component != "" {
		for _, pr := range found {
			if strings.HasSuffix(pr.HeadRef, "--components--"+component) || strings.Contains(pr.Title, " "+component+" ") {
				pick = pr
				break
			}
		}
	}
	r := &api.ReleasePR{Number: pick.Number, Title: pick.Title, URL: pick.URL, State: pick.State, Checks: pick.Checks.State}
	if v, ok := conventional.ParseVersion(pick.Title); ok {
		r.Version = v.String()
	}
	return r
}
