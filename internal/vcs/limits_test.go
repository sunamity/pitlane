package vcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

// A check run or commit status failing on page 2 fails the pull request; more checks than the
// sync reads are never passing.
func TestChecksPagination(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 1, Title: "a", HeadRef: "a", HeadSHA: sha(1), BaseRef: "main", State: "open", Updated: now0},
			{Number: 2, Title: "b", HeadRef: "b", HeadSHA: sha(2), BaseRef: "main", State: "open", Updated: now0},
			{Number: 3, Title: "c", HeadRef: "c", HeadSHA: sha(3), BaseRef: "main", State: "open", Updated: now0},
		}
		for i := range 150 {
			run := vcstest.CheckRun{Name: fmt.Sprintf("check-%d", i), Status: "completed", Conclusion: "success"}
			if i == 120 {
				run.Conclusion = "failure"
			}
			f.CheckRuns[sha(1)] = append(f.CheckRuns[sha(1)], run)
			st := vcstest.Status{Context: fmt.Sprintf("status-%d", i), State: "success"}
			if i == 130 {
				st.State = "error"
			}
			f.Statuses[sha(2)] = append(f.Statuses[sha(2)], st)
		}
		for i := range 350 {
			f.CheckRuns[sha(3)] = append(f.CheckRuns[sha(3)], vcstest.CheckRun{Name: fmt.Sprint(i), Status: "completed", Conclusion: "success"})
		}
	})
	defer func(n int) { maxPages = n }(maxPages)
	maxPages = 3 // 300 checks read
	e.mustSync()
	prs := e.prs()
	if c := prs[1].Checks; c.State != api.ChecksFailing || c.Failing != 1 || c.Passing != 149 || c.Failed[0] != "check-120" || c.Truncated {
		t.Errorf("a check run failing on page 2: %+v", c)
	}
	if c := prs[2].Checks; c.State != api.ChecksFailing || c.Failed[0] != "status-130" {
		t.Errorf("a status failing on page 2: %+v", c)
	}
	if c := prs[3].Checks; c.State != api.ChecksPending || !c.Truncated || c.Passing != 300 {
		t.Errorf("more checks than read: %+v", c)
	}
}

// Open pull requests are read page by page up to the cap (then truncated, and said so);
// closed ones until one was updated before the window.
func TestPullRequestPagination(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.gh.Do(func(f *vcstest.Fake) {
		for n := 1; n <= 150; n++ {
			f.PRs = append(f.PRs, vcstest.PR{Number: n, Title: fmt.Sprint(n), HeadRef: fmt.Sprint("b", n), HeadSHA: sha(n), BaseRef: "main", State: "open",
				Updated: now0.Add(-time.Duration(n) * time.Minute)})
		}
		for n := 1001; n <= 1150; n++ { // closed over 150 days: 14 within the window (day 14 included)
			at := now0.Add(-time.Duration(n-1000) * 24 * time.Hour)
			f.PRs = append(f.PRs, vcstest.PR{Number: n, Title: fmt.Sprint(n), HeadRef: fmt.Sprint("b", n), HeadSHA: sha(n), BaseRef: "main", State: "closed",
				Updated: at, Closed: &at})
		}
	})
	e.mustSync()
	open, closed := 0, 0
	for _, p := range e.prs() {
		if p.State == api.PROpen {
			open++
		} else {
			closed++
		}
	}
	if open != 150 || closed != 14 || e.s.Status(e.p).Truncated {
		t.Fatalf("open %d, closed %d, truncated %v", open, closed, e.s.Status(e.p).Truncated)
	}
	for _, r := range e.gh.Log() {
		if strings.Contains(r.Path, "state=closed") && strings.Contains(r.Path, "page=2") {
			t.Errorf("read closed pull requests past the window: %s", r.Path)
		}
	}

	defer func(n int) { maxPages = n }(maxPages)
	maxPages = 1
	e.mustSync()
	if st := e.s.Status(e.p); !st.Truncated {
		t.Fatalf("not truncated: %+v", st)
	}
	ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true)
	if len(ck) != 2 || !ck[1].Warn || !strings.Contains(ck[1].Detail, "more open or recently closed pull requests") {
		t.Errorf("doctor: %+v", ck)
	}
}

// The release PR carries the checks of its head commit.
func TestReleasePRChecks(t *testing.T) {
	e := newEnv(t, api.ReleasePlease)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = append(f.PRs, vcstest.PR{Number: 9, Title: "chore(main): release 1.4.0", HeadRef: "release-please--branches--main", HeadSHA: sha(9), BaseRef: "main",
			State: "open", Updated: now0, Labels: []string{"autorelease: pending"}})
		f.CheckRuns[sha(9)] = []vcstest.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	})
	e.mustSync()
	if r := e.release(); r.ReleasePR == nil || r.ReleasePR.Checks != api.ChecksPassing {
		t.Fatalf("release PR: %+v", r.ReleasePR)
	}
}

// A BREAKING CHANGE footer in a squash-merge commit's body makes its pull request breaking.
func TestBreakingFooter(t *testing.T) {
	e := newEnv(t, api.ReleaseConventional)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) {
		f.Compares["v1.3.0...main"] = vcstest.Compare{Status: "ahead", Commits: []vcstest.Commit{
			{SHA: sha(104), Message: "feat: export (#4)\n\nBREAKING CHANGE: the CSV columns changed"},
		}}
	})
	e.mustSync()
	r := e.release()
	if len(r.Waiting.Feat) != 1 || r.Waiting.Feat[0].Number != 4 || !r.Waiting.Feat[0].Breaking || r.Next != "2.0.0" {
		t.Fatalf("release: %+v", r)
	}
	// Capped: the next version is a lower bound.
	e.gh.Do(func(f *vcstest.Fake) {
		c := f.Compares["v1.3.0...main"]
		c.Total = 900
		f.Compares["v1.3.0...main"] = c
	})
	e.clock.add(time.Hour)
	e.mustSync()
	if r := e.release(); !r.NextAtLeast || r.Next != "2.0.0" {
		t.Fatalf("capped: %+v", r)
	}
}

func TestReleasePRComponents(t *testing.T) {
	api1 := api.PullRequest{Number: 1, Title: "chore: release api 2.0.0", HeadRef: "release-please--branches--main--components--api"}
	web := api.PullRequest{Number: 2, Title: "chore: release web 1.1.0", HeadRef: "release-please--branches--main--components--web"}
	plain := api.PullRequest{Number: 3, Title: "chore(main): release 3.0.0", HeadRef: "release-please--branches--main"}
	for _, c := range []struct {
		prs     []api.PullRequest
		pattern string
		want    int
	}{
		{[]api.PullRequest{api1, web}, "web-v*", 2},
		{[]api.PullRequest{api1}, "web-v*", 0},  // another component's: not ours
		{[]api.PullRequest{api1, web}, "v*", 0}, // only components, the pattern names none
		{[]api.PullRequest{plain, api1}, "v*", 3},
		{[]api.PullRequest{plain}, "web-v*", 0},
		{[]api.PullRequest{{Number: 4, Title: "chore: release web 1.2.0", HeadRef: "release-please--branches--main"}}, "web-v*", 4},
	} {
		got := 0
		if r := releasePR(c.prs, c.pattern); r != nil {
			got = r.Number
		}
		if got != c.want {
			t.Errorf("%s: release PR #%d, want #%d (0: none)", c.pattern, got, c.want)
		}
	}
}

// The token file must be private to the server's user; its path never shows to read callers.
func TestTokenFilePermissions(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	os.Chmod(e.file, 0o644)
	if err := e.sync(); err == nil || !strings.Contains(err.Error(), "mode 0644") || strings.Contains(err.Error(), e.file) {
		t.Fatalf("a world-readable token: %v", err)
	}
	ck := e.s.Doctor(e.ctx, []api.Project{e.p}, false)
	if len(ck) != 1 || ck[0].OK || !strings.Contains(ck[0].Detail, "chmod 600") || strings.Contains(ck[0].Detail, e.file) {
		t.Errorf("doctor for read: %+v", ck)
	}
	if ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true); !strings.Contains(ck[0].Detail, e.file) {
		t.Errorf("doctor for operate names no file: %+v", ck)
	}
	if st := e.s.Status(e.p); st.Connected || strings.Contains(st.Detail, e.file) {
		t.Errorf("status: %+v", st)
	}
	os.Chmod(e.file, 0o600)
	e.mustSync()
	if ck := e.s.Doctor(e.ctx, []api.Project{e.p}, false); strings.Contains(ck[0].Detail, e.file) {
		t.Errorf("doctor for read names the file: %+v", ck[0])
	}
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	os.Chown(e.file, 4242, -1)
	if err := e.sync(); err == nil || !strings.Contains(err.Error(), "belongs to uid 4242") {
		t.Fatalf("another user's token: %v", err)
	}
}

// A body over the limit is an error, not silently cut.
func TestHugeBody(t *testing.T) {
	gh := vcstest.New(repo, token)
	defer gh.Close()
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 1, Title: strings.Repeat("x", 4096), HeadRef: "a", HeadSHA: sha(1), BaseRef: "main", State: "open", Updated: now0}}
	})
	g := NewGitHub(gh.URL, repo, token, http.DefaultClient, &Limiter{}, time.Now)
	defer func(n int64) { maxBody = n }(maxBody)
	old := maxBody
	maxBody = 1024
	if _, _, err := g.PullRequests(context.Background(), true, time.Time{}); err == nil || !strings.Contains(err.Error(), "response too large") {
		t.Fatalf("huge body: %v", err)
	}
	maxBody = old
	if prs, _, err := g.PullRequests(context.Background(), true, time.Time{}); err != nil || len(prs) != 1 {
		t.Fatalf("under the limit: %v %d", err, len(prs))
	}
}

// Rate limited halfway through the open pull requests, the sync stores what it read.
func TestRateLimitedPartial(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) { f.Remaining, f.Reset = Reserve+3, now0.Add(time.Hour) })
	var rl *RateLimitError
	if err := e.sync(); !errors.As(err, &rl) {
		t.Fatalf("want a rate limit, got %v", err)
	}
	prs := e.prs()
	if len(prs) != 3 || prs[1].Title != "feat: login form" {
		t.Fatalf("stored %d pull requests: %+v", len(prs), prs)
	}
}

// A project that loses its vcs leaves the syncer's state.
func TestForgetProject(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	e.s.syncDue(e.ctx)
	if len(e.s.projects) != 1 {
		t.Fatalf("projects: %d", len(e.s.projects))
	}
	spec := e.p.Spec
	spec.VCS = nil
	if _, err := e.st.ApplyProject(e.ctx, api.DefaultOrg, spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	e.s.syncDue(e.ctx)
	if len(e.s.projects) != 0 {
		t.Fatalf("projects after vcs was removed: %d", len(e.s.projects))
	}
}

// A sync past its deadline fails (and backs off) instead of hanging.
func TestSyncDeadline(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	s := New(e.st, Options{TokenFile: e.file, APIURL: e.gh.URL, Now: e.clock.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Deadline: 50 * time.Millisecond, HTTP: &http.Client{Transport: blocking{}}})
	start := time.Now()
	if err := s.SyncNow(e.ctx, e.p); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("deadline: %v after %v", err, time.Since(start))
	}
	if st := s.Status(e.p); st.Connected {
		t.Errorf("status: %+v", st)
	}
}

// blocking is a transport that answers only when the request's context ends.
type blocking struct{}

func (blocking) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}
