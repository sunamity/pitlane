package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/conventional"
)

// DefaultGitHubAPI is the GitHub REST API; serve.yaml's github_api_url replaces it (GitHub
// Enterprise Server, tests).
const DefaultGitHubAPI = "https://api.github.com"

// HTTPError is a response the host refused.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// RateLimitError says the host's rate limit is used up until Until.
type RateLimitError struct{ Until time.Time }

func (e *RateLimitError) Error() string {
	return "rate limited until " + e.Until.UTC().Format(time.RFC3339)
}

func isStatus(err error, status int) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == status
}

// Limiter is the rate limit state of one token, shared by every repository it reads. A request
// waits for nothing: while the limit is used up, it fails at once with a RateLimitError.
type Limiter struct {
	mu    sync.Mutex
	until time.Time
}

// Reserve is how many requests of the hourly budget the sync leaves untouched: below it, it
// stops until the limit resets.
const Reserve = 50

// secondaryBackoff is the pause after a secondary rate limit that names no time.
const secondaryBackoff = time.Minute

// Blocked returns until when requests are held back (zero when they are not).
func (l *Limiter) Blocked(now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.until) {
		return l.until
	}
	return time.Time{}
}

func (l *Limiter) block(until time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if until.After(l.until) {
		l.until = until
	}
}

// GitHub reads one repository through the GitHub REST API. GET responses are cached by URL with
// their ETag, and asked for again with If-None-Match: a 304 costs no rate limit.
type GitHub struct {
	api, repo, token string
	hc               *http.Client
	limiter          *Limiter
	now              func() time.Time

	mu     sync.Mutex
	cache  map[string]cached
	pruned time.Time
}

type cached struct {
	etag string
	body []byte
	next bool      // the answer named a next page
	used time.Time // last answered from or stored
}

// Cache limits: entries unused for cacheIdle are dropped (old commits' checks), and the cache
// starts over when it reaches cacheMax entries all the same.
const (
	cacheMax  = 4000
	cacheIdle = 30 * time.Minute
)

// Limits of what is read (variables for tests): a response body over maxBody is an error,
// never truncated; a list longer than maxPages pages of 100 is truncated, and says so.
var (
	maxBody  int64 = 16 << 20
	maxPages       = 10
)

// MaxListed is how many items of a list the sync reads.
func MaxListed() int { return maxPages * 100 }

// ValidAPIURL accepts an absolute https URL without credentials, query or fragment: the sync
// sends its token there. Plain http only to a loopback address, for tests.
func ValidAPIURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return err
	case u.Host == "" || !u.IsAbs():
		return errors.New("want an absolute URL such as https://github.example.com/api/v3")
	case u.User != nil:
		return errors.New("must not carry credentials")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return errors.New("must have no query or fragment")
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http":
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil && ip.Unmap().IsLoopback() || u.Hostname() == "localhost" {
			return nil
		}
		return errors.New("http only to a loopback address (tests); use https")
	}
	return errors.New("want https")
}

// NewGitHub returns a client of repo (owner/name) at apiURL with token.
func NewGitHub(apiURL, repo, token string, hc *http.Client, limiter *Limiter, now func() time.Time) *GitHub {
	return &GitHub{api: strings.TrimSuffix(apiURL, "/"), repo: repo, token: token, hc: hc, limiter: limiter, now: now, cache: map[string]cached{}}
}

// get reads path (under /repos/<repo>) into out, answered from the cache on a 304.
func (g *GitHub) get(ctx context.Context, path string, query url.Values, out any) error {
	_, err := g.do(ctx, path, query, out, true)
	return err
}

// pagesOf reads a paginated list: page 1, 2, … while the answer's Link header names a next
// page, at most maxPages; each decoded page goes to each, which may stop early (false). It
// reports whether the cap left pages unread.
func pagesOf[P any](ctx context.Context, g *GitHub, path string, query url.Values, each func(P) (more bool)) (truncated bool, err error) {
	q := maps.Clone(query)
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", "100")
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var p P
		next, err := g.do(ctx, path, q, &p, true)
		if err != nil {
			return false, err
		}
		switch more := each(p); {
		case !next || !more:
			return false, nil
		case page == maxPages:
			return true, nil
		}
	}
}

// do sends one GET and decodes the body into out. It reports whether the Link header names a
// next page (remembered with a cached answer, so a 304 knows it too).
func (g *GitHub) do(ctx context.Context, path string, query url.Values, out any, useCache bool) (next bool, err error) {
	_, next, err = g.request(ctx, path, query, out, useCache)
	return next, err
}

// request is do, returning the response headers too (doctor reads the token's expiry).
func (g *GitHub) request(ctx context.Context, path string, query url.Values, out any, useCache bool) (http.Header, bool, error) {
	now := g.now()
	if until := g.limiter.Blocked(now); !until.IsZero() {
		return nil, false, &RateLimitError{Until: until}
	}
	u := g.api + "/repos/" + g.repo + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	g.header(req)
	g.mu.Lock()
	c, hit := g.cache[u]
	g.mu.Unlock()
	hit = hit && useCache
	if hit {
		req.Header.Set("If-None-Match", c.etag)
	}
	res, err := g.hc.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > maxBody {
		return res.Header, false, fmt.Errorf("GET %s: response too large (over %s)", path, api.FormatMem(maxBody))
	}
	g.rate(res)
	next := strings.Contains(res.Header.Get("Link"), `rel="next"`)
	switch {
	case res.StatusCode == http.StatusNotModified && hit:
		body, next = c.body, c.next
		g.remember(u, c, now)
	case res.StatusCode == http.StatusOK:
		if etag := res.Header.Get("ETag"); etag != "" && useCache {
			g.remember(u, cached{etag: etag, body: body, next: next}, now)
		}
	default:
		return res.Header, false, g.refused(res, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return res.Header, false, fmt.Errorf("GET %s: %w", path, err)
		}
	}
	return res.Header, next, nil
}

// header sets what every request to the API carries.
func (g *GitHub) header(req *http.Request) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pitlane")
	req.Header.Set("Authorization", "Bearer "+g.token)
}

// remember caches an answer, used at now. Entries unused for cacheIdle go first.
func (g *GitHub) remember(u string, c cached, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cache) >= cacheMax || now.Sub(g.pruned) > cacheIdle {
		maps.DeleteFunc(g.cache, func(_ string, e cached) bool { return now.Sub(e.used) > cacheIdle })
		g.pruned = now
		if len(g.cache) >= cacheMax*3/4 { // not worth scanning again at the next insert
			clear(g.cache)
		}
	}
	c.used = now
	g.cache[u] = c
}

// rate records the rate limit headers: below Reserve requests left, the sync stops until reset.
func (g *GitHub) rate(res *http.Response) {
	rem, err := strconv.Atoi(res.Header.Get("X-RateLimit-Remaining"))
	if err != nil || rem > Reserve {
		return
	}
	if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		g.limiter.block(time.Unix(reset, 0))
	}
}

// refused turns a non-2xx answer into an error. A 403 or 429 is a rate limit when no requests
// are left, when it says when to retry, or when it says so; any other 403 is a permission.
func (g *GitHub) refused(res *http.Response, body []byte) error {
	var msg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &msg)
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests {
		now := g.now()
		if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil {
			g.limiter.block(now.Add(time.Duration(s) * time.Second))
		} else if res.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				g.limiter.block(time.Unix(reset, 0))
			} else {
				g.limiter.block(now.Add(secondaryBackoff))
			}
		} else if res.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(msg.Message), "rate limit") {
			g.limiter.block(now.Add(secondaryBackoff))
		}
		if until := g.limiter.Blocked(now); !until.IsZero() {
			return &RateLimitError{Until: until}
		}
	}
	return &HTTPError{Status: res.StatusCode, Message: msg.Message}
}

// ---- pull requests ----

type ghUser struct {
	Login string `json:"login"`
}

type ghPR struct {
	Number             int        `json:"number"`
	Title              string     `json:"title"`
	Body               string     `json:"body"`
	HTMLURL            string     `json:"html_url"`
	State              string     `json:"state"`
	Draft              bool       `json:"draft"`
	User               ghUser     `json:"user"`
	Head               ghRef      `json:"head"`
	Base               ghRef      `json:"base"`
	Labels             []ghLabel  `json:"labels"`
	RequestedReviewers []ghUser   `json:"requested_reviewers"`
	RequestedTeams     []ghTeam   `json:"requested_teams"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ClosedAt           *time.Time `json:"closed_at"`
	MergedAt           *time.Time `json:"merged_at"`
	MergeCommitSHA     string     `json:"merge_commit_sha"`
}

type ghRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghTeam struct {
	Slug string `json:"slug"`
}

func (p ghPR) pullRequest() api.PullRequest {
	out := api.PullRequest{Number: p.Number, Title: p.Title, Body: api.CutUTF8(p.Body, api.PRBodyMax), Author: p.User.Login, URL: p.HTMLURL, HeadRef: p.Head.Ref,
		HeadSHA: p.Head.SHA, BaseRef: p.Base.Ref, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, ClosedAt: p.ClosedAt, Checks: api.Checks{State: api.ChecksNone}}
	switch {
	case p.MergedAt != nil:
		out.State, out.MergedAt, out.MergeSHA = api.PRMerged, p.MergedAt, p.MergeCommitSHA
	case p.State == "closed":
		out.State = api.PRClosed
	case p.Draft:
		out.State = api.PRDraft
	default:
		out.State = api.PROpen
	}
	for _, l := range p.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	for _, r := range p.RequestedReviewers {
		out.Reviewers = append(out.Reviewers, r.Login)
	}
	for _, t := range p.RequestedTeams {
		out.Reviewers = append(out.Reviewers, "team:"+t.Slug)
	}
	return out
}

// PullRequests lists the open pull requests, or those closed since `since`, most recently
// updated first. It pages through them, at most maxPages: closed ones until one was last
// updated before since. truncated reports that the cap left some unread.
func (g *GitHub) PullRequests(ctx context.Context, open bool, since time.Time) (out []api.PullRequest, truncated bool, err error) {
	q := url.Values{"sort": {"updated"}, "direction": {"desc"}, "state": {"open"}}
	if !open {
		q.Set("state", "closed")
	}
	truncated, err = pagesOf(ctx, g, "/pulls", q, func(prs []ghPR) bool {
		for _, p := range prs {
			if !open && p.UpdatedAt.Before(since) {
				return false // sorted by update: the rest are older
			}
			if !open && (p.ClosedAt == nil || p.ClosedAt.Before(since)) {
				continue
			}
			out = append(out, p.pullRequest())
		}
		return true
	})
	return out, truncated, err
}

// PullRequest reads one pull request.
func (g *GitHub) PullRequest(ctx context.Context, number int) (api.PullRequest, error) {
	var p ghPR
	err := g.get(ctx, fmt.Sprintf("/pulls/%d", number), nil, &p)
	return p.pullRequest(), err
}

// Review is the review decision of a pull request from each reviewer's latest review that
// approved, requested changes or was dismissed: changes requested wins, then approved; without
// either, review_required while reviewers are requested.
func (g *GitHub) Review(ctx context.Context, pr api.PullRequest) (string, error) {
	latest := map[string]string{}
	type review struct {
		User  ghUser `json:"user"`
		State string `json:"state"`
	}
	_, err := pagesOf(ctx, g, fmt.Sprintf("/pulls/%d/reviews", pr.Number), nil, func(reviews []review) bool {
		for _, r := range reviews { // oldest first
			switch r.State {
			case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
				latest[r.User.Login] = r.State
			}
		}
		return true
	})
	if err != nil {
		return "", err
	}
	approved := false
	for _, s := range latest {
		if s == "CHANGES_REQUESTED" {
			return api.ReviewChangesRequested, nil
		}
		approved = approved || s == "APPROVED"
	}
	switch {
	case approved:
		return api.ReviewApproved, nil
	case len(pr.Reviewers) > 0:
		return api.ReviewRequired, nil
	}
	return "", nil
}

// Checks counts the check runs and commit statuses on a commit, paging through both, and
// summarises them (api.Checks.Summarize). A check run passes when it completed as success,
// neutral or skipped, fails when it completed otherwise (failure, timed_out, cancelled,
// action_required, startup_failure, stale), and is pending until it completes; a status passes
// on success, is pending on pending, else fails. When the token may not read check runs (403,
// no Checks permission), it counts commit statuses only and says so.
func (g *GitHub) Checks(ctx context.Context, sha string) (api.Checks, error) {
	var c api.Checks
	type checkRuns struct {
		CheckRuns []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	runsCut, err := pagesOf(ctx, g, "/commits/"+url.PathEscape(sha)+"/check-runs", nil, func(page checkRuns) bool {
		for _, r := range page.CheckRuns {
			switch {
			case r.Status != "completed":
				c.Pending++
			case r.Conclusion == "success" || r.Conclusion == "neutral" || r.Conclusion == "skipped":
				c.Passing++
			default:
				c.Fail(r.Name)
			}
		}
		return true
	})
	switch {
	case isStatus(err, http.StatusForbidden):
		c.StatusesOnly = true
	case err != nil:
		return c, err
	}
	type statuses struct {
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	statusCut, err := pagesOf(ctx, g, "/commits/"+url.PathEscape(sha)+"/status", nil, func(page statuses) bool {
		for _, st := range page.Statuses {
			switch st.State {
			case "success":
				c.Passing++
			case "pending":
				c.Pending++
			default:
				c.Fail(st.Context)
			}
		}
		return true
	})
	if err != nil {
		return c, err
	}
	c.Truncated = runsCut || statusCut
	c.Summarize()
	return c, nil
}

// ---- tags and commits ----

// Tags lists the names of the repository's tags (one page of 100: the host lists the newest
// first).
func (g *GitHub) Tags(ctx context.Context) ([]string, error) {
	var tags []struct {
		Name string `json:"name"`
	}
	if err := g.get(ctx, "/tags", url.Values{"per_page": {"100"}}, &tags); err != nil {
		return nil, err
	}
	out := make([]string, len(tags))
	for i, t := range tags {
		out[i] = t.Name
	}
	return out, nil
}

type ghCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Author  *struct {
		Login string `json:"login"`
	} `json:"author"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
}

func (c ghCommit) change() api.Change {
	typ, breaking := conventional.Parse(c.Commit.Message)
	title, _, _ := strings.Cut(c.Commit.Message, "\n")
	author := c.Commit.Author.Name
	if c.Author != nil && c.Author.Login != "" {
		author = c.Author.Login
	}
	return api.Change{Type: typ, Breaking: breaking, SHA: c.SHA, Title: strings.TrimSpace(title), Author: author, URL: c.HTMLURL}
}

// Comparison is how head relates to base: status ahead, behind, identical or diverged, and the
// commits after base (oldest first, at most the host's page).
type Comparison struct {
	Status  string
	Commits []api.Change
	Total   int
}

// Compare compares base...head.
func (g *GitHub) Compare(ctx context.Context, base, head string) (Comparison, error) {
	var c struct {
		Status       string     `json:"status"`
		TotalCommits int        `json:"total_commits"`
		Commits      []ghCommit `json:"commits"`
	}
	// Not cached: a comparison is large, and the latest tag's moves with every merge.
	if _, err := g.do(ctx, "/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head), nil, &c, false); err != nil {
		return Comparison{}, err
	}
	out := Comparison{Status: c.Status, Total: c.TotalCommits}
	for _, cm := range c.Commits {
		out.Commits = append(out.Commits, cm.change())
	}
	return out, nil
}

// Contains reports whether tag contains commit: tag...commit is behind or identical. The answer
// is asked once per tag, so it is not kept in the ETag cache.
//
// A commit the host does not know (checked before it was pushed, or pushed elsewhere) is not
// contained: the compare's 404 or 422 is false, not an error, once a read of tag itself shows
// the 404 is not the repository's or tag's (gone, misnamed, or out of the token's reach).
// Every other failure, and that read's, stays an error.
func (g *GitHub) Contains(ctx context.Context, tag, commit string) (bool, error) {
	var c struct {
		Status string `json:"status"`
	}
	if _, err := g.do(ctx, "/compare/"+url.PathEscape(tag)+"..."+url.PathEscape(commit), url.Values{"per_page": {"1"}}, &c, false); err != nil {
		if !isStatus(err, http.StatusNotFound) && !isStatus(err, http.StatusUnprocessableEntity) {
			return false, err
		}
		if rerr := g.get(ctx, "/commits/"+url.PathEscape(tag), nil, &struct{}{}); rerr != nil {
			return false, rerr
		}
		return false, nil
	}
	return c.Status == "behind" || c.Status == "identical", nil
}

// Commits lists the newest commits of a branch (one page of 100), oldest first.
func (g *GitHub) Commits(ctx context.Context, branch string) ([]api.Change, error) {
	var cs []ghCommit
	if err := g.get(ctx, "/commits", url.Values{"sha": {branch}, "per_page": {"100"}}, &cs); err != nil {
		return nil, err
	}
	out := make([]api.Change, len(cs))
	for i, c := range cs {
		out[len(cs)-1-i] = c.change()
	}
	return out, nil
}

// ---- doctor ----

// Probe is what doctor learns about the token and the repository.
type Probe struct {
	Repo    error      // reading the repository
	Checks  error      // reading check runs (a 403: no Checks permission)
	Expires *time.Time // the token's expiry, if the host names one
}

// expiryHeader names a fine-grained or OAuth token's expiry.
const expiryHeader = "github-authentication-token-expiration"

// Probe reads the repository and the check runs of ref, uncached, for doctor.
func (g *GitHub) Probe(ctx context.Context, ref string) Probe {
	var p Probe
	hdr, _, err := g.request(ctx, "", nil, nil, false)
	p.Repo = err
	if hdr != nil {
		p.Expires = parseExpiry(hdr.Get(expiryHeader))
	}
	if err == nil {
		_, p.Checks = g.do(ctx, "/commits/"+url.PathEscape(ref)+"/check-runs", url.Values{"per_page": {"1"}}, nil, false)
	}
	return p
}

// parseExpiry reads the expiry header ("2026-12-31 12:00:00 UTC" or "… -0700"); nil when absent
// or unreadable.
func parseExpiry(v string) *time.Time {
	v = strings.TrimSpace(v)
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700", time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}
