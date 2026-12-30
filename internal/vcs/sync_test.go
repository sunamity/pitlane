package vcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/sqlite"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

const (
	repo  = "example-org/app"
	token = "test-token-not-real"
)

var now0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

// clock is a settable clock; Run reads it from its own goroutine.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (c *clock) add(d time.Duration) { c.set(c.now().Add(d)) }

type env struct {
	t     *testing.T
	ctx   context.Context
	gh    *vcstest.Fake
	st    *sqlite.Store
	s     *Syncer
	clock *clock
	p     api.Project
	file  string
}

func sha(n int) string { return fmt.Sprintf("%040x", n) }

func newEnv(t *testing.T, convention string) *env {
	t.Helper()
	ctx := context.Background()
	c := &clock{t: now0}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir(), Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	spec := api.ProjectSpec{Project: "app", Image: "registry.example.com/app:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make test", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: repo, Release: &api.ReleaseSpec{Convention: convention}}}
	res, err := st.ApplyProject(ctx, api.DefaultOrg, spec, false, "admin")
	if err != nil {
		t.Fatal(err)
	}
	gh := vcstest.New(repo, token)
	t.Cleanup(gh.Close)
	file := filepath.Join(t.TempDir(), "github.token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(st, Options{TokenFile: file, APIURL: gh.URL, Now: c.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return &env{t: t, ctx: ctx, gh: gh, st: st, s: s, clock: c, p: res.Project, file: file}
}

func (e *env) sync() error {
	e.t.Helper()
	return e.s.SyncNow(e.ctx, e.p)
}

func (e *env) mustSync() {
	e.t.Helper()
	if err := e.sync(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) prs() map[int]api.PullRequest {
	e.t.Helper()
	prs, err := e.st.PullRequests(e.ctx, api.DefaultOrg, "app", repo)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[int]api.PullRequest{}
	for _, p := range prs {
		out[p.Number] = p
	}
	return out
}

func (e *env) workEvents() int {
	e.t.Helper()
	evs, err := e.st.Events(e.ctx, api.DefaultOrg, store.EventQuery{Types: []string{api.EvWorkUpdated}})
	if err != nil {
		e.t.Fatal(err)
	}
	return len(evs)
}

func (e *env) release() api.NextRelease {
	e.t.Helper()
	rs, err := e.st.ReleaseState(e.ctx, api.DefaultOrg, "app", repo)
	if err != nil {
		e.t.Fatal(err)
	}
	prs, _ := e.st.PullRequests(e.ctx, api.DefaultOrg, "app", repo)
	return NextRelease(*e.p.Spec.VCS, rs, prs)
}

func at(d time.Duration) *time.Time {
	t := now0.Add(d)
	return &t
}

// standard sets up open pull requests in every review and check state, a merged one and one
// closed before the window.
func (e *env) standard() {
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 1, Title: "feat: login form", Author: "dev-a", HeadRef: "feature/login", HeadSHA: sha(1), BaseRef: "main", State: "open", Updated: now0.Add(-time.Hour), Labels: []string{"ui"}},
			{Number: 2, Title: "fix: crash on empty list", Author: "dev-b", HeadRef: "fix/empty", HeadSHA: sha(2), BaseRef: "main", State: "open", Updated: now0.Add(-2 * time.Hour), Reviewers: []string{"dev-a"}},
			{Number: 3, Title: "docs: readme", Author: "dev-c", HeadRef: "docs/readme", HeadSHA: sha(3), BaseRef: "main", State: "open", Draft: true, Updated: now0.Add(-3 * time.Hour)},
			{Number: 4, Title: "feat: export", Author: "dev-a", HeadRef: "feature/export", HeadSHA: sha(4), BaseRef: "main", State: "closed", Updated: now0.Add(-24 * time.Hour), Closed: at(-24 * time.Hour), Merged: at(-24 * time.Hour), MergeSHA: sha(104)},
			{Number: 5, Title: "feat: abandoned", Author: "dev-b", HeadRef: "feature/old", HeadSHA: sha(5), BaseRef: "main", State: "closed", Updated: now0.Add(-20 * 24 * time.Hour), Closed: at(-20 * 24 * time.Hour)},
		}
		f.CheckRuns[sha(1)] = []vcstest.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}, {Name: "lint", Status: "completed", Conclusion: "failure"}}
		f.Statuses[sha(1)] = []vcstest.Status{{Context: "ci/deploy-preview", State: "success"}}
		f.CheckRuns[sha(2)] = []vcstest.CheckRun{{Name: "build", Status: "in_progress"}}
		f.Statuses[sha(3)] = []vcstest.Status{{Context: "ci", State: "success"}}
		f.Reviews[1] = []vcstest.Review{{User: "dev-b", State: "CHANGES_REQUESTED"}, {User: "dev-b", State: "APPROVED"}, {User: "dev-c", State: "COMMENTED"}}
		f.Reviews[3] = []vcstest.Review{{User: "dev-a", State: "APPROVED"}, {User: "dev-b", State: "CHANGES_REQUESTED"}}
		f.Tags = []string{"v1.3.0"}
		f.Compares["v1.3.0...main"] = vcstest.Compare{Status: "ahead", Commits: []vcstest.Commit{{SHA: sha(104), Message: "feat: export (#4)", Author: "dev-a"}}}
		f.Compares["v1.3.0..."+sha(104)] = vcstest.Compare{Status: "ahead"}
	})
}

func TestSyncPullRequests(t *testing.T) {
	e := newEnv(t, api.ReleaseConventional)
	e.standard()
	e.mustSync()
	prs := e.prs()
	if len(prs) != 4 {
		t.Fatalf("stored %d pull requests (the one closed before the window must not be): %+v", len(prs), prs)
	}
	p1 := prs[1]
	if p1.State != api.PROpen || p1.Author != "dev-a" || p1.HeadRef != "feature/login" || p1.HeadSHA != sha(1) || p1.URL != "https://github.com/"+repo+"/pull/1" ||
		len(p1.Labels) != 1 || p1.Review != api.ReviewApproved {
		t.Errorf("pr 1: %+v", p1)
	}
	if c := p1.Checks; c.State != api.ChecksFailing || c.Passing != 2 || c.Failing != 1 || c.Failed[0] != "lint" || c.StatusesOnly {
		t.Errorf("pr 1 checks: %+v", c)
	}
	if p2 := prs[2]; p2.Checks.State != api.ChecksPending || p2.Review != api.ReviewRequired || p2.Reviewers[0] != "dev-a" {
		t.Errorf("pr 2: %+v", p2)
	}
	if p3 := prs[3]; p3.State != api.PRDraft || p3.Review != api.ReviewChangesRequested || p3.Checks.State != api.ChecksPassing {
		t.Errorf("pr 3: %+v", p3)
	}
	if p4 := prs[4]; p4.State != api.PRMerged || p4.MergeSHA != sha(104) || p4.MergedAt == nil || p4.ReleasedIn != "" {
		t.Errorf("pr 4: %+v", p4)
	}
	if n := e.workEvents(); n != 1 {
		t.Errorf("work.updated events: %d", n)
	}
	st := e.s.Status(e.p)
	if !st.Configured || !st.Connected || st.SyncedAt == nil || st.Detail != "" || st.Repo != repo {
		t.Errorf("status: %+v", st)
	}

	// The stages, by checks alone (no job): pr 1's fail, pr 2's are pending.
	stages, err := e.st.Work(e.ctx, api.DefaultOrg, e.p)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range stages {
		for _, it := range s.Items {
			got[it.Key] = s.Stage
		}
	}
	if got["pr:1"] != api.StageFailed || got["pr:2"] != api.StageTesting || got["pr:4"] != api.StageMerged {
		t.Errorf("stages: %v", got)
	}
}

// A second sync with nothing changed is answered from the ETag cache: every request is
// conditional, every answer a 304, no rate limit is spent, and nothing is stored or emitted.
func TestSyncETags(t *testing.T) {
	e := newEnv(t, api.ReleaseConventional)
	e.standard()
	e.mustSync()
	e.gh.Log()
	var before int
	e.gh.Do(func(f *vcstest.Fake) { before = f.Remaining })
	e.mustSync()
	log := e.gh.Log()
	if len(log) == 0 {
		t.Fatal("no requests")
	}
	compares := 0
	for _, r := range log {
		if strings.Contains(r.Path, "/compare/") { // never cached: large, and moving
			compares++
			continue
		}
		if !r.Conditional || r.Status != 304 {
			t.Errorf("%s: conditional %v, status %d", r.Path, r.Conditional, r.Status)
		}
		if strings.Contains(r.Path, "/reviews") {
			t.Errorf("reviews read again though no pull request was updated: %s", r.Path)
		}
	}
	e.gh.Do(func(f *vcstest.Fake) {
		if f.Remaining != before-compares {
			t.Errorf("304s spent rate limit: %d -> %d (%d compares)", before, f.Remaining, compares)
		}
	})
	if n := e.workEvents(); n != 1 {
		t.Errorf("an unchanged sync emitted work.updated (%d events)", n)
	}

	// A changed check is read (200) and stored, and emits one event.
	e.gh.Do(func(f *vcstest.Fake) {
		f.CheckRuns[sha(2)] = []vcstest.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
	})
	e.mustSync()
	if c := e.prs()[2].Checks; c.State != api.ChecksPassing {
		t.Errorf("updated checks: %+v", c)
	}
	if n := e.workEvents(); n != 2 {
		t.Errorf("events after a change: %d", n)
	}
}

func TestSyncRateLimit(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	reset := now0.Add(10 * time.Minute)
	e.gh.Do(func(f *vcstest.Fake) { f.Remaining, f.Reset = 0, reset })
	var rl *RateLimitError
	if err := e.sync(); !errors.As(err, &rl) || !rl.Until.Equal(reset.Truncate(time.Second)) {
		t.Fatalf("want a rate limit until %v, got %v", reset, err)
	}
	st := e.s.Status(e.p)
	if st.RateLimitedUntil == nil || st.Connected {
		t.Errorf("status: %+v", st)
	}
	// While blocked, nothing is sent.
	e.gh.Log()
	e.gh.Do(func(f *vcstest.Fake) { f.Remaining = 5000 })
	e.clock.set(now0.Add(5 * time.Minute))
	e.s.syncDue(e.ctx)
	if err := e.sync(); !errors.As(err, &rl) {
		t.Fatalf("not held back: %v", err)
	}
	if log := e.gh.Log(); len(log) != 0 {
		t.Fatalf("requests while rate limited: %+v", log)
	}
	// After the reset it carries on.
	e.clock.set(reset.Add(time.Second))
	e.mustSync()
	if len(e.prs()) != 4 {
		t.Fatal("not synced after the reset")
	}

	// Running low (below Reserve) stops the sync until the reset, before the limit is gone.
	e.gh.Do(func(f *vcstest.Fake) { f.Remaining, f.Reset = Reserve, e.clock.now().Add(time.Hour) })
	e.gh.Do(func(f *vcstest.Fake) { f.PRs[0].Updated = f.PRs[0].Updated.Add(time.Minute) }) // a change, so a 200 is spent
	if err := e.sync(); !errors.As(err, &rl) {
		t.Fatalf("low limit: %v", err)
	}

	// A secondary rate limit with Retry-After.
	e.clock.add(2 * time.Hour)
	e.gh.Do(func(f *vcstest.Fake) { f.Remaining, f.RetryAfter = 5000, 90 })
	if err := e.sync(); !errors.As(err, &rl) || !rl.Until.Equal(e.clock.now().Add(90*time.Second)) {
		t.Fatalf("secondary limit: %v", err)
	}
}

// A token without Checks: read gets 403 on check runs (no rate limit headers saying so): the
// sync counts commit statuses only and says so; doctor warns.
func TestSyncChecksForbidden(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) { f.ChecksForbidden = true })
	e.mustSync()
	c := e.prs()[1].Checks
	if !c.StatusesOnly || c.State != api.ChecksPassing || c.Passing != 1 || c.Failing != 0 {
		t.Errorf("checks: %+v", c)
	}
	if !e.s.Status(e.p).StatusesOnly {
		t.Error("status does not say statuses only")
	}
	checks := e.s.Doctor(e.ctx, []api.Project{e.p}, true)
	var found bool
	for _, ck := range checks {
		if ck.Name == "github app" {
			found = true
			if !ck.OK || !ck.Warn || !strings.Contains(ck.Detail, "Checks: read") {
				t.Errorf("doctor: %+v", ck)
			}
		}
	}
	if !found {
		t.Fatalf("doctor: %+v", checks)
	}
}

func TestSyncReleasePlease(t *testing.T) {
	e := newEnv(t, api.ReleasePlease)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = append(f.PRs,
			vcstest.PR{Number: 9, Title: "chore(main): release 1.4.0", Author: "release-bot", HeadRef: "release-please--branches--main", HeadSHA: sha(9), BaseRef: "main", State: "open", Updated: now0, Labels: []string{"autorelease: pending"}},
			// Merged before v1.3.0: not among the commits after it, so released, with no compare.
			vcstest.PR{Number: 8, Title: "fix: old", HeadRef: "fix/old", HeadSHA: sha(8), BaseRef: "main", State: "closed", Updated: now0.Add(-48 * time.Hour), Closed: at(-48 * time.Hour), Merged: at(-48 * time.Hour), MergeSHA: sha(108)},
		)
		f.Tags = []string{"web-v9.0.0", "v1.3.0", "v1.2.0", "latest"}
	})
	e.mustSync()
	for _, req := range e.gh.Log() {
		if strings.Contains(req.Path, "/compare/") && !strings.Contains(req.Path, "...main") {
			t.Errorf("compared a merge commit though the commits after the tag were listed: %s", req.Path)
		}
	}
	if p := e.prs()[8]; p.ReleasedIn != "v1.3.0" {
		t.Errorf("pr 8: %+v", p)
	}
	r := e.release()
	if r.ReleasePR == nil || r.ReleasePR.Number != 9 || r.ReleasePR.Version != "1.4.0" || r.Next != "1.4.0" || r.Current != "1.3.0" || r.LatestTag != "v1.3.0" {
		t.Fatalf("release: %+v %+v", r, r.ReleasePR)
	}
	// PR 4 (merged, not in v1.3.0) waits as a feat; its squash commit is not listed twice.
	if len(r.Waiting.Feat) != 1 || r.Waiting.Feat[0].Number != 4 || len(r.Waiting.Other) != 0 {
		t.Errorf("waiting: %+v", r.Waiting)
	}

	// A monorepo: the release PR of the component the tag pattern names.
	if got := releasePR([]api.PullRequest{
		{Number: 1, Title: "chore: release api 2.0.0", HeadRef: "release-please--branches--main--components--api"},
		{Number: 2, Title: "chore: release web 1.1.0", HeadRef: "release-please--branches--main--components--web"},
	}, "web-v*"); got == nil || got.Number != 2 || got.Version != "1.1.0" {
		t.Errorf("monorepo release PR: %+v", got)
	}
}

func TestSyncConventionalNext(t *testing.T) {
	e := newEnv(t, api.ReleaseConventional)
	e.standard()
	e.gh.Do(func(f *vcstest.Fake) {
		f.Compares["v1.3.0...main"] = vcstest.Compare{Status: "ahead", Total: 300, Commits: []vcstest.Commit{
			{SHA: sha(104), Message: "feat: export (#4)"},
			{SHA: sha(200), Message: "fix(api): timeout\n\nBREAKING CHANGE: the field moved", Author: "dev-b"},
			{SHA: sha(201), Message: "chore: deps"},
		}}
	})
	e.mustSync()
	r := e.release()
	if r.Next != "2.0.0" || !r.Capped || len(r.Waiting.Fix) != 1 || !r.Waiting.Fix[0].Breaking || r.Waiting.Fix[0].Author != "dev-b" || len(r.Waiting.Other) != 1 {
		t.Fatalf("release: %+v", r)
	}

	// An empty repository (no default branch yet) syncs, with nothing waiting.
	empty := newEnv(t, api.ReleaseConventional)
	empty.mustSync()
	if r := empty.release(); r.Next != "" || len(r.Waiting.Other) != 0 || !empty.s.Status(empty.p).Connected {
		t.Fatalf("empty repository: %+v", r)
	}

	// No matching tag yet: the branch's commits, from 0.0.0.
	e2 := newEnv(t, api.ReleaseConventional)
	e2.gh.Do(func(f *vcstest.Fake) {
		f.BranchCommits["main"] = []vcstest.Commit{{SHA: sha(2), Message: "feat: second"}, {SHA: sha(1), Message: "chore: init"}}
	})
	e2.mustSync()
	r = e2.release()
	if r.Next != "0.1.0" || r.Current != "" || len(r.Waiting.Feat) != 1 || r.Waiting.Other[0].Title != "chore: init" {
		t.Fatalf("first release: %+v", r)
	}
}

// A merged pull request is released when the latest tag contains its merge commit: comparing
// tag...merge, the tag is behind it or identical. Not contained (ahead), it is compared again
// only when a new tag appears.
func TestSyncReleased(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.gh.Do(func(f *vcstest.Fake) {
		for i, n := range []int{10, 11, 12} {
			f.PRs = append(f.PRs, vcstest.PR{Number: n, Title: fmt.Sprintf("feat: %d", n), HeadRef: fmt.Sprintf("f/%d", n), HeadSHA: sha(n), BaseRef: "main",
				State: "closed", Updated: now0.Add(-time.Duration(i+1) * time.Hour), Closed: at(-time.Hour), Merged: at(-time.Hour), MergeSHA: sha(100 + n)})
		}
		f.Tags = []string{"v1.3.0"}
		f.Compares["v1.3.0..."+sha(110)] = vcstest.Compare{Status: "behind"}
		f.Compares["v1.3.0..."+sha(111)] = vcstest.Compare{Status: "identical"}
		f.Compares["v1.3.0..."+sha(112)] = vcstest.Compare{Status: "ahead"}
	})
	e.mustSync()
	prs := e.prs()
	if prs[10].ReleasedIn != "v1.3.0" || prs[11].ReleasedIn != "v1.3.0" || prs[12].ReleasedIn != "" {
		t.Fatalf("released: %q %q %q", prs[10].ReleasedIn, prs[11].ReleasedIn, prs[12].ReleasedIn)
	}
	e.gh.Log()
	e.mustSync()
	for _, r := range e.gh.Log() {
		if strings.Contains(r.Path, "/compare/") {
			t.Errorf("compared again with no new tag: %s", r.Path)
		}
	}
	e.gh.Do(func(f *vcstest.Fake) {
		f.Tags = []string{"v1.4.0", "v1.3.0"}
		f.Compares["v1.4.0..."+sha(112)] = vcstest.Compare{Status: "behind"}
	})
	e.mustSync()
	prs = e.prs()
	if prs[12].ReleasedIn != "v1.4.0" || prs[10].ReleasedIn != "v1.3.0" {
		t.Fatalf("after v1.4.0: %q %q", prs[12].ReleasedIn, prs[10].ReleasedIn)
	}
	r := e.release()
	if len(r.Released) != 2 || r.Released[0].Tag != "v1.4.0" || r.Next != "" || r.Current != "1.4.0" {
		t.Errorf("release: %+v", r)
	}
	stages, _ := e.st.Work(e.ctx, api.DefaultOrg, e.p)
	for _, s := range stages {
		if s.Stage == api.StageReleased && len(s.Items) != 3 {
			t.Errorf("released stage: %+v", s.Items)
		}
	}
}

// An open pull request that left the open list is read on its own: merged since.
func TestSyncVanished(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	e.mustSync()
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs[1].State, f.PRs[1].Closed, f.PRs[1].Merged, f.PRs[1].MergeSHA = "closed", at(0), at(0), sha(102)
	})
	if err := e.s.sync(e.ctx, e.p, false); err != nil { // the open list only
		t.Fatal(err)
	}
	if p := e.prs()[2]; p.State != api.PRMerged || p.MergeSHA != sha(102) || p.Checks.State != api.ChecksPending {
		t.Errorf("vanished: %+v", p)
	}
}

func TestSyncToken(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	os.Remove(e.file)
	if err := e.sync(); err == nil || !strings.Contains(err.Error(), "cannot read github_token_file") || strings.Contains(err.Error(), token) {
		t.Fatalf("missing file: %v", err)
	}
	st := e.s.Status(e.p)
	if st.Connected || !strings.Contains(st.Detail, "cannot read github_token_file") {
		t.Errorf("status: %+v", st)
	}
	if ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true); len(ck) != 1 || ck[0].OK || ck[0].Next == "" {
		t.Errorf("doctor without a token: %+v", ck)
	}
	none := New(e.st, Options{})
	if st := none.Status(e.p); st.Connected || st.Detail != "no github_token_file in serve.yaml" {
		t.Errorf("no token file: %+v", st)
	}
	if ck := none.Doctor(e.ctx, nil, true); ck != nil {
		t.Errorf("doctor with nothing configured: %+v", ck)
	}
	// A wrong token is refused (401) and not logged anywhere we return.
	os.WriteFile(e.file, []byte("wrong"), 0o600)
	if err := e.sync(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong token: %v", err)
	}
	// The rotated (right) token is picked up at the next sync.
	os.WriteFile(e.file, []byte(token), 0o600)
	e.mustSync()
	if !e.s.Status(e.p).Connected {
		t.Error("not connected after rotation")
	}

	// Expiry: within 14 days warns; the header's absence is no expiry.
	e.gh.Do(func(f *vcstest.Fake) { f.Expiry = now0.Add(5 * 24 * time.Hour).Format("2006-01-02 15:04:05 MST") })
	ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true)
	if len(ck) != 2 || ck[0].Name != "github token" || !ck[0].Warn || !strings.Contains(ck[0].Detail, "in 5 days") || ck[1].Warn || !ck[1].OK {
		t.Errorf("doctor, expiring: %+v", ck)
	}
	e.gh.Do(func(f *vcstest.Fake) { f.Expiry = now0.Add(90 * 24 * time.Hour).Format("2006-01-02 15:04:05 -0700") })
	if ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true); ck[0].Warn || !strings.Contains(ck[0].Detail, "expires 2026-05-31") {
		t.Errorf("doctor, far expiry: %+v", ck[0])
	}
	e.gh.Do(func(f *vcstest.Fake) { f.Expiry = "" })
	if ck := e.s.Doctor(e.ctx, []api.Project{e.p}, true); !strings.Contains(ck[0].Detail, "no expiry") {
		t.Errorf("doctor, no expiry: %+v", ck[0])
	}
	// A repository the token cannot read.
	other := e.p
	v := *e.p.Spec.VCS
	v.Repo = "example-org/private"
	other.Name, other.Spec.VCS = "private", &v
	if ck := e.s.Doctor(e.ctx, []api.Project{other}, true); ck[1].OK || !strings.Contains(ck[1].Detail, "404") {
		t.Errorf("doctor, unreadable repo: %+v", ck)
	}
}

// Run syncs at once and when kicked; a failure backs off from seconds.
func TestRunAndKick(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.standard()
	e.s.o.Tick = time.Hour
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.s.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	// The status, not the stored rows, says that the sync is over and the next one is scheduled:
	// a kick before that would be lost.
	waitFor(t, func() bool { return e.s.Status(e.p).SyncedAt != nil })
	if n := len(e.prs()); n != 4 {
		t.Fatalf("%d pull requests after the first sync, want 4", n)
	}

	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs[0].Title = "feat: login form, renamed"
		f.Tags = []string{"v1.4.0"}
	})
	e.s.Kick("app") // within kickAfter of the last try: ignored
	time.Sleep(50 * time.Millisecond)
	if e.prs()[1].Title != "feat: login form" {
		t.Fatal("a kick right after a sync synced again")
	}
	// Later, a kick syncs the open pull requests; the release waits until the last full sync is
	// a minute old.
	e.clock.add(kickAfter + time.Second)
	e.s.Kick("app")
	waitFor(t, func() bool { return e.prs()[1].Title == "feat: login form, renamed" })
	if rs, _ := e.st.ReleaseState(e.ctx, api.DefaultOrg, "app", repo); rs.LatestTag != "v1.3.0" {
		t.Fatalf("a kick within a minute of the full sync read the release: %+v", rs)
	}
	e.clock.add(time.Minute)
	e.s.Kick("app")
	waitFor(t, func() bool {
		rs, _ := e.st.ReleaseState(e.ctx, api.DefaultOrg, "app", repo)
		return rs.LatestTag == "v1.4.0"
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestParseExpiry(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-31 12:00:00 UTC":   "2026-12-31T12:00:00Z",
		"2026-12-31 12:00:00 -0700": "2026-12-31T19:00:00Z",
	} {
		if got := parseExpiry(in); got == nil || got.Format(time.RFC3339) != want {
			t.Errorf("parseExpiry(%q) = %v", in, got)
		}
	}
	if parseExpiry("") != nil || parseExpiry("soon") != nil {
		t.Error("parsed nonsense")
	}
}

func TestLatestTag(t *testing.T) {
	tags := []string{"web-v2.0.0", "v1.10.0", "v1.9.0", "v2.0.0-rc.1", "nightly"}
	if got := latestTag(tags, "v*"); got != "v2.0.0-rc.1" {
		t.Errorf("v*: %q", got)
	}
	if got := latestTag(tags, "web-v*"); got != "web-v2.0.0" {
		t.Errorf("web-v*: %q", got)
	}
	if got := latestTag(tags, "release-*"); got != "" {
		t.Errorf("no match: %q", got)
	}
}
