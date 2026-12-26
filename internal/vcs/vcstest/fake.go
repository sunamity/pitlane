// Package vcstest is a fake GitHub REST API for tests of the VCS sync: pull requests, reviews,
// check runs, commit statuses, tags, compare and commits of one repository, with ETags (a
// matching If-None-Match gets 304 and costs no rate limit), a rate limit that can run out, and
// check runs that can be forbidden.
package vcstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PR is a pull request.
type PR struct {
	Number    int
	Title     string
	Body      string
	Author    string
	HeadRef   string
	HeadSHA   string
	BaseRef   string
	State     string // open | closed
	Draft     bool
	Labels    []string
	Reviewers []string
	Created   time.Time
	Updated   time.Time
	Closed    *time.Time
	Merged    *time.Time
	MergeSHA  string
}

// Review is a pull request review.
type Review struct {
	User  string
	State string // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
}

// CheckRun is a check run on a commit.
type CheckRun struct {
	Name       string
	Status     string // queued | in_progress | completed
	Conclusion string // success | failure | …
}

// Status is a commit status.
type Status struct {
	Context string
	State   string // success | pending | failure | error
}

// Commit is a commit on a branch or in a comparison.
type Commit struct {
	SHA     string
	Message string
	Author  string
}

// Compare is the answer to base...head.
type Compare struct {
	Status  string // ahead | behind | identical | diverged
	Commits []Commit
	Total   int // default len(Commits)
}

// IssueComment is a comment posted on a pull request, with the token that posted it.
type IssueComment struct {
	Number int
	Body   string
	Token  string
}

// Request is one request the fake answered.
type Request struct {
	Path        string // path and query
	Status      int
	Conditional bool // it carried If-None-Match
}

// Fake is the fake GitHub.
type Fake struct {
	*httptest.Server
	Repo  string // owner/name
	Token string

	mu              sync.Mutex
	PRs             []PR
	Reviews         map[int][]Review
	CheckRuns       map[string][]CheckRun // by commit
	Statuses        map[string][]Status   // by commit
	ChecksForbidden bool                  // check runs answer 403 (a token without Checks: read)
	Tags            []string              // newest first; each points at a commit of its own
	Compares        map[string]Compare    // by "base...head"
	BranchCommits   map[string][]Commit   // by branch, newest first
	Expiry          string                // github-authentication-token-expiration header
	Remaining       int                   // requests left; each answer that is not a 304 takes one
	Reset           time.Time
	RetryAfter      int // when > 0, the next request gets a secondary rate limit with Retry-After
	Requests        []Request
	// WriteToken is the token that may post comments (POST /issues/{n}/comments); reads
	// accept only Token, comments only WriteToken.
	WriteToken string
	Comments   []IssueComment
}

// New starts a fake GitHub for repo, accepting token.
func New(repo, token string) *Fake {
	f := &Fake{Repo: repo, Token: token, Reviews: map[int][]Review{}, CheckRuns: map[string][]CheckRun{}, Statuses: map[string][]Status{},
		Compares: map[string]Compare{}, BranchCommits: map[string][]Commit{}, Remaining: 5000, Reset: time.Now().Add(time.Hour)}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Do changes the fake's state under its lock.
func (f *Fake) Do(fn func(f *Fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// Log returns the requests answered so far and forgets them.
func (f *Fake) Log() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.Requests
	f.Requests = nil
	return out
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status := f.answer(w, r)
	f.Requests = append(f.Requests, Request{Path: r.URL.RequestURI(), Status: status, Conditional: r.Header.Get("If-None-Match") != ""})
}

func writeJSON(w http.ResponseWriter, status int, v any) int {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
	return status
}

func (f *Fake) answer(w http.ResponseWriter, r *http.Request) int {
	h := w.Header()
	if r.Method == http.MethodPost {
		return f.comment(w, r)
	}
	if r.Header.Get("Authorization") != "Bearer "+f.Token {
		return writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	}
	if f.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(f.RetryAfter))
		f.RetryAfter = 0
		return writeJSON(w, http.StatusForbidden, map[string]string{"message": "You have exceeded a secondary rate limit."})
	}
	h.Set("X-RateLimit-Reset", strconv.FormatInt(f.Reset.Unix(), 10))
	if f.Remaining <= 0 {
		h.Set("X-RateLimit-Remaining", "0")
		return writeJSON(w, http.StatusForbidden, map[string]string{"message": "API rate limit exceeded"})
	}
	if f.Expiry != "" {
		h.Set("github-authentication-token-expiration", f.Expiry)
	}
	prefix := "/repos/" + f.Repo
	path, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok || r.Method != http.MethodGet {
		return f.send(w, r, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
	q := r.URL.Query()
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "":
		return f.send(w, r, http.StatusOK, map[string]any{"full_name": f.Repo, "default_branch": "main"})
	case path == "/pulls":
		var out []map[string]any
		prs := slices.Clone(f.PRs)
		slices.SortFunc(prs, func(a, b PR) int { return b.Updated.Compare(a.Updated) })
		for _, p := range prs {
			if q.Get("state") == p.State || q.Get("state") == "all" {
				out = append(out, f.pr(p))
			}
		}
		return f.send(w, r, http.StatusOK, emptyIfNil(paginate(w, r, out)))
	case len(parts) == 2 && parts[0] == "pulls":
		n, _ := strconv.Atoi(parts[1])
		for _, p := range f.PRs {
			if p.Number == n {
				return f.send(w, r, http.StatusOK, f.pr(p))
			}
		}
	case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "reviews":
		n, _ := strconv.Atoi(parts[1])
		var out []map[string]any
		for _, rv := range f.Reviews[n] {
			out = append(out, map[string]any{"user": map[string]string{"login": rv.User}, "state": rv.State})
		}
		return f.send(w, r, http.StatusOK, emptyIfNil(paginate(w, r, out)))
	case len(parts) == 3 && parts[0] == "commits" && parts[2] == "check-runs":
		if f.ChecksForbidden {
			return f.send(w, r, http.StatusForbidden, map[string]string{"message": "Resource not accessible by personal access token"})
		}
		var runs []map[string]any
		for _, c := range f.CheckRuns[parts[1]] {
			runs = append(runs, map[string]any{"name": c.Name, "status": c.Status, "conclusion": c.Conclusion})
		}
		return f.send(w, r, http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": emptyIfNil(paginate(w, r, runs))})
	case len(parts) == 3 && parts[0] == "commits" && parts[2] == "status":
		var sts []map[string]any
		for _, s := range f.Statuses[parts[1]] {
			sts = append(sts, map[string]any{"context": s.Context, "state": s.State})
		}
		return f.send(w, r, http.StatusOK, map[string]any{"total_count": len(sts), "statuses": emptyIfNil(paginate(w, r, sts))})
	case path == "/tags":
		var out []map[string]any
		for i, t := range f.Tags {
			out = append(out, map[string]any{"name": t, "commit": map[string]string{"sha": fmt.Sprintf("%040x", 0xa000+i)}})
		}
		return f.send(w, r, http.StatusOK, emptyIfNil(out))
	case len(parts) == 2 && parts[0] == "compare":
		c, ok := f.Compares[parts[1]]
		if !ok {
			break
		}
		return f.send(w, r, http.StatusOK, map[string]any{"status": c.Status, "total_commits": max(c.Total, len(c.Commits)), "commits": f.commits(c.Commits)})
	case len(parts) == 2 && parts[0] == "commits": // one commit, by sha or a ref naming it
		ref := parts[1]
		if cs, ok := f.BranchCommits[ref]; ok && len(cs) > 0 {
			return f.send(w, r, http.StatusOK, f.commits(cs[:1])[0])
		}
		for _, cs := range f.BranchCommits {
			for _, c := range cs {
				if c.SHA == ref {
					return f.send(w, r, http.StatusOK, f.commits([]Commit{c})[0])
				}
			}
		}
	case path == "/commits":
		cs, ok := f.BranchCommits[q.Get("sha")]
		if !ok {
			break
		}
		return f.send(w, r, http.StatusOK, f.commits(cs))
	}
	return f.send(w, r, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

// comment answers POST /repos/<repo>/issues/<n>/comments, for WriteToken only.
func (f *Fake) comment(w http.ResponseWriter, r *http.Request) int {
	path, _ := strings.CutPrefix(r.URL.Path, "/repos/"+f.Repo)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 3 || parts[0] != "issues" || parts[2] != "comments" {
		return writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if f.WriteToken == "" || token != f.WriteToken {
		return writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by personal access token"})
	}
	n, _ := strconv.Atoi(parts[1])
	var body struct{ Body string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Body == "" {
		return writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
	}
	f.Comments = append(f.Comments, IssueComment{Number: n, Body: body.Body, Token: token})
	return writeJSON(w, http.StatusCreated, map[string]any{"id": len(f.Comments), "body": body.Body})
}

// send answers with v and an ETag of its body: 304 when If-None-Match matches it (no rate limit
// taken), else 200 (one request of the limit).
func (f *Fake) send(w http.ResponseWriter, r *http.Request, status int, v any) int {
	body, _ := json.Marshal(v)
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	if status == http.StatusOK {
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(f.Remaining))
			w.WriteHeader(http.StatusNotModified)
			return http.StatusNotModified
		}
	}
	f.Remaining--
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(f.Remaining))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
	return status
}

func (f *Fake) pr(p PR) map[string]any {
	labels := []map[string]string{}
	for _, l := range p.Labels {
		labels = append(labels, map[string]string{"name": l})
	}
	reviewers := []map[string]string{}
	for _, r := range p.Reviewers {
		reviewers = append(reviewers, map[string]string{"login": r})
	}
	created := p.Created
	if created.IsZero() {
		created = p.Updated
	}
	return map[string]any{
		"number": p.Number, "title": p.Title, "body": prBody(p.Body), "html_url": fmt.Sprintf("https://github.com/%s/pull/%d", f.Repo, p.Number),
		"state": p.State, "draft": p.Draft, "user": map[string]string{"login": p.Author},
		"head": map[string]string{"ref": p.HeadRef, "sha": p.HeadSHA}, "base": map[string]string{"ref": p.BaseRef},
		"labels": labels, "requested_reviewers": reviewers, "requested_teams": []any{},
		"created_at": created, "updated_at": p.Updated, "closed_at": p.Closed, "merged_at": p.Merged, "merge_commit_sha": p.MergeSHA,
	}
}

// prBody is a pull request's body as GitHub sends it: null when empty.
func prBody(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (f *Fake) commits(cs []Commit) []map[string]any {
	out := []map[string]any{}
	for _, c := range cs {
		out = append(out, map[string]any{"sha": c.SHA, "html_url": fmt.Sprintf("https://github.com/%s/commit/%s", f.Repo, c.SHA),
			"author": map[string]string{"login": c.Author}, "commit": map[string]any{"message": c.Message, "author": map[string]string{"name": c.Author}}})
	}
	return out
}

// paginate returns the page of items that per_page and page (default 30 and 1) ask for, and
// names the next page in a Link header as GitHub does.
func paginate[T any](w http.ResponseWriter, r *http.Request, items []T) []T {
	per, err := strconv.Atoi(r.URL.Query().Get("per_page"))
	if err != nil || per <= 0 {
		per = 30
	}
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page <= 0 {
		page = 1
	}
	from := min((page-1)*per, len(items))
	to := min(from+per, len(items))
	if to < len(items) {
		next := *r.URL
		q := next.Query()
		q.Set("page", strconv.Itoa(page+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s>; rel="next"`, r.Host, next.RequestURI()))
	}
	return items[from:to]
}

func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
