package vcs

import (
	"slices"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

// withIssues gives the project the issue key WEB and files issues WEB-1..WEB-n.
func (e *env) withIssues(n int) {
	e.t.Helper()
	spec := e.p.Spec
	spec.Issues = &api.IssuesSpec{Key: "WEB"}
	res, err := e.st.ApplyProject(e.ctx, api.DefaultOrg, spec, false, "admin")
	if err != nil {
		e.t.Fatal(err)
	}
	e.p = res.Project
	for i := range n {
		if _, err := e.st.CreateIssue(e.ctx, api.DefaultOrg, store.IssueInput{Project: "app", Title: "issue " + string(rune('a'+i)), Actor: "dev-a"}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) issue(n int) api.Issue {
	e.t.Helper()
	is, err := e.st.Issue(e.ctx, api.DefaultOrg, "app", n, store.ActivityPage{})
	if err != nil {
		e.t.Fatal(err)
	}
	return is
}

func (e *env) issueEvents() int {
	e.t.Helper()
	evs, err := e.st.Events(e.ctx, api.DefaultOrg, store.EventQuery{Types: []string{api.EvIssueLinked, api.EvIssueUpdated}})
	if err != nil {
		e.t.Fatal(err)
	}
	return len(evs)
}

func linkRefs(is api.Issue) []string {
	var out []string
	for _, l := range is.Links {
		out = append(out, l.Kind+" "+l.Ref+" "+l.Source+" "+l.By)
	}
	return out
}

func closedBy(is api.Issue) []api.IssueActivity {
	var out []api.IssueActivity
	for _, a := range is.Activity {
		if a.Kind == api.ActClosedBy {
			out = append(out, a)
		}
	}
	return out
}

// merge marks pull request n merged now with merge commit sha(100+n).
func merge(f *vcstest.Fake, now time.Time, numbers ...int) {
	for i := range f.PRs {
		if slices.Contains(numbers, f.PRs[i].Number) {
			t := now
			f.PRs[i].State, f.PRs[i].Updated, f.PRs[i].Closed, f.PRs[i].Merged, f.PRs[i].MergeSHA = "closed", now, &t, &t, sha(100+f.PRs[i].Number)
		}
	}
}

// The sync links each issue a pull request mentions (title, body, head branch) once, and on the
// merge closes those it says it closes: a closing keyword before the id, or the id in the branch.
// A plain mention only links; a closed issue stays as it is; a reopened one stays open.
func TestSyncIssues(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.withIssues(7)
	e.mustSync() // nothing yet
	if _, err := e.st.UpdateIssue(e.ctx, api.DefaultOrg, "app", 5, store.IssueChange{Status: ptr(api.IssueDone)}, "dev-a"); err != nil {
		t.Fatal(err)
	}
	pr := func(n int, title, body, branch string) vcstest.PR {
		return vcstest.PR{Number: n, Title: title, Body: body, Author: "dev-a", HeadRef: branch, HeadSHA: sha(n), BaseRef: "main", State: "open",
			Updated: now0.Add(-time.Hour)}
	}
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			pr(10, "Login form", "Fixes WEB-1\n\nSee also WEB-2.", "feat/login"),
			pr(11, "feat: export", "", "feat/web-3-export"),
			pr(12, "WEB-4: tidy the settings", "", "chore/tidy"),
			pr(13, "fix: empty state", "closes: WEB-5", "fix/empty"),
			pr(14, "fix: crash", "Fixes WEB-99", "fix/crash"),
			pr(15, "lower-case web-6 is no id", "", "docs/readme"),
		}
	})
	before := e.issueEvents()
	e.mustSync()
	want := map[int][]string{
		1: {"pr pr:10 auto vcs"}, 2: {"pr pr:10 auto vcs"}, 3: {"pr pr:11 auto vcs"}, 4: {"pr pr:12 auto vcs"}, 5: {"pr pr:13 auto vcs"}, 6: nil, 7: nil,
	}
	for n, w := range want {
		is := e.issue(n)
		if got := linkRefs(is); !slices.Equal(got, w) {
			t.Errorf("WEB-%d links: %v, want %v", n, got, w)
		}
		if n != 5 && is.Status != api.IssueTodo || len(closedBy(is)) > 0 {
			t.Errorf("WEB-%d closed by an open pull request: %s %+v", n, is.Status, is.Activity)
		}
	}
	if is := e.issue(1); is.Activity[len(is.Activity)-1].Kind != api.ActLinked || is.Activity[len(is.Activity)-1].By != api.VCSActor {
		t.Errorf("link activity: %+v", is.Activity)
	}
	if got := e.issueEvents() - before; got != 5 {
		t.Errorf("issue events of the first sync: %d, want 5", got)
	}

	// Syncing again links nothing again: no activity, no revision, no event.
	snap := map[int]api.Issue{}
	for n := 1; n <= 7; n++ {
		snap[n] = e.issue(n)
	}
	events := e.issueEvents()
	e.clock.add(time.Minute)
	e.mustSync()
	for n := 1; n <= 7; n++ {
		is := e.issue(n)
		if len(is.Activity) != len(snap[n].Activity) || is.Revision != snap[n].Revision || !is.UpdatedAt.Equal(snap[n].UpdatedAt) {
			t.Errorf("WEB-%d changed by a sync that saw nothing new: %+v", n, is.Activity)
		}
	}
	if got := e.issueEvents(); got != events {
		t.Errorf("an unchanged sync emitted %d issue events", got-events)
	}

	// A link a person removed stays removed; a mention gone from the pull request keeps its link.
	if err := e.st.UnlinkIssue(e.ctx, api.DefaultOrg, "app", 2, api.LinkPR, "pr:10", "dev-a"); err != nil {
		t.Fatal(err)
	}
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs[2].Title, f.PRs[2].Updated = "chore: tidy the settings", now0.Add(-30*time.Minute)
	})
	e.mustSync()
	if got := linkRefs(e.issue(2)); got != nil {
		t.Errorf("WEB-2 linked again after an unlink: %v", got)
	}
	if got := linkRefs(e.issue(4)); len(got) != 1 {
		t.Errorf("WEB-4 lost its link with the mention: %v", got)
	}

	// The merges, seen by a sync of the open pull requests only (each read one by one).
	e.clock.add(time.Minute)
	e.gh.Do(func(f *vcstest.Fake) { merge(f, e.clock.now(), 10, 11, 12, 13, 14) })
	if err := e.s.sync(e.ctx, e.p, false); err != nil {
		t.Fatal(err)
	}
	for n, wantStatus := range map[int]string{1: api.IssueDone, 2: api.IssueTodo, 3: api.IssueDone, 4: api.IssueTodo, 5: api.IssueDone, 6: api.IssueTodo} {
		if is := e.issue(n); is.Status != wantStatus {
			t.Errorf("WEB-%d after the merges: %s, want %s", n, is.Status, wantStatus)
		}
	}
	for n, pr := range map[int]int{1: 10, 3: 11} {
		is := e.issue(n)
		cb := closedBy(is)
		if len(cb) != 1 || cb[0].By != api.VCSActor || cb[0].Data["ref"] != api.PRSubject(pr) || cb[0].Data["pr"] != float64(pr) ||
			cb[0].Data["merge_sha"] != sha(100+pr) || is.ClosedAt == nil {
			t.Errorf("WEB-%d closed_by: %+v", n, is.Activity)
		}
		if st := is.Activity[len(is.Activity)-2]; st.Kind != api.ActStatus || st.Data["to"] != api.IssueDone || st.By != api.VCSActor {
			t.Errorf("WEB-%d status entry: %+v", n, st)
		}
	}
	closed, err := store.IssueStatuses("closed")
	if err != nil {
		t.Fatal(err)
	}
	if l, err := e.st.Issues(e.ctx, api.DefaultOrg, store.IssueFilter{Projects: []string{"app"}, Statuses: closed}); err != nil || len(l.Issues) != 3 {
		t.Errorf("closed issues listed: %+v %v", l, err)
	}
	if is := e.issue(5); len(closedBy(is)) != 0 || len(is.Activity) != len(snap[5].Activity) {
		t.Errorf("WEB-5, closed already, was touched: %+v", is.Activity)
	}

	// Reopened, an issue stays open: the merge was seen. So do the full syncs after it, also for
	// an issue that was closed already when its pull request merged.
	for _, n := range []int{1, 5} {
		if _, err := e.st.UpdateIssue(e.ctx, api.DefaultOrg, "app", n, store.IssueChange{Status: ptr(api.IssueInProgress)}, "dev-a"); err != nil {
			t.Fatal(err)
		}
	}
	e.clock.add(time.Minute)
	e.mustSync()
	if is := e.issue(1); is.Status != api.IssueInProgress || len(closedBy(is)) != 1 {
		t.Errorf("WEB-1 closed again: %s %+v", is.Status, is.Activity)
	}
	if is := e.issue(5); is.Status != api.IssueInProgress || len(closedBy(is)) != 0 {
		t.Errorf("WEB-5 closed after it was reopened: %s %+v", is.Status, is.Activity)
	}

	// A pull request first seen merged (the closed list of a full sync) links and closes.
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = append(f.PRs, pr(16, "Resolves: WEB-6", "", "feat/six"))
		merge(f, e.clock.now(), 16)
	})
	e.mustSync()
	if is := e.issue(6); is.Status != api.IssueDone || !slices.Equal(linkRefs(is), []string{"pr pr:16 auto vcs"}) || len(closedBy(is)) != 1 {
		t.Errorf("WEB-6: %s %v %+v", is.Status, linkRefs(is), is.Activity)
	}
	if is := e.issue(7); len(is.Activity) != 1 {
		t.Errorf("WEB-7 was touched: %+v", is.Activity)
	}
}

// The first sync of a repository sees pull requests merged long ago: they link the issues they
// name but close none filed after they merged, nor any before the project had issues (an import
// that keeps numbers, say).
func TestSyncIssuesNoRetroactiveClose(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.withIssues(0)
	for n, created := range map[int]time.Time{1: now0, 2: now0.Add(-48 * time.Hour)} {
		in := api.IssueImport{Number: n, Title: "imported", CreatedBy: "dev-a", CreatedAt: created,
			External: api.IssueExternal{System: "tracker", ID: string(rune('a' + n))}}
		if _, err := e.st.ImportIssue(e.ctx, api.DefaultOrg, "app", in, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	// WEB-3 is filed an hour after the project's first issue; pull request 22 merged before it.
	e.clock.add(time.Hour)
	if _, err := e.st.CreateIssue(e.ctx, api.DefaultOrg, store.IssueInput{Project: "app", Title: "later", Actor: "dev-a"}); err != nil {
		t.Fatal(err)
	}
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 20, Title: "Fixes WEB-1", HeadRef: "feat/a", HeadSHA: sha(20), BaseRef: "main", State: "open", Updated: now0.Add(-26 * time.Hour)},
			{Number: 21, Title: "login", HeadRef: "feat/web-2-login", HeadSHA: sha(21), BaseRef: "main", State: "open", Updated: now0.Add(-26 * time.Hour)},
			{Number: 22, Title: "Fixes WEB-3", HeadRef: "feat/c", HeadSHA: sha(22), BaseRef: "main", State: "open", Updated: now0},
		}
		merge(f, now0.Add(-24*time.Hour), 20, 21)
		merge(f, now0.Add(30*time.Minute), 22)
	})
	e.mustSync()
	for n, pr := range map[int]string{1: "pr:20", 2: "pr:21", 3: "pr:22"} {
		is := e.issue(n)
		if is.Status != api.IssueTodo || len(closedBy(is)) != 0 || !slices.Equal(linkRefs(is), []string{"pr " + pr + " auto vcs"}) {
			t.Errorf("WEB-%d: %s %v %+v", n, is.Status, linkRefs(is), is.Activity)
		}
	}
}

// An issue imported after a pull request merged is not closed by it, though the project had
// issues then and the issue's created_at (the other tracker's) is older still.
func TestSyncIssuesImportedLater(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.clock.set(now0.Add(-30 * 24 * time.Hour))
	e.withIssues(1) // WEB-1 claims the key a month ago
	e.clock.set(now0)
	in := api.IssueImport{Number: 2, Title: "imported", CreatedBy: "dev-a", CreatedAt: now0.Add(-365 * 24 * time.Hour),
		External: api.IssueExternal{System: "tracker", ID: "x2"}}
	if _, err := e.st.ImportIssue(e.ctx, api.DefaultOrg, "app", in, "admin"); err != nil {
		t.Fatal(err)
	}
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 40, Title: "fix: a", Body: "Fixes WEB-1\nFixes WEB-2", HeadRef: "fix/a", HeadSHA: sha(40), BaseRef: "main",
			State: "open", Updated: now0.Add(-8 * 24 * time.Hour)}}
		merge(f, now0.Add(-7*24*time.Hour), 40)
	})
	e.mustSync()
	if is := e.issue(1); is.Status != api.IssueDone || len(closedBy(is)) != 1 {
		t.Errorf("WEB-1, filed before the merge: %s %+v", is.Status, is.Activity)
	}
	if is := e.issue(2); is.Status != api.IssueTodo || len(closedBy(is)) != 0 || !slices.Equal(linkRefs(is), []string{"pr pr:40 auto vcs"}) {
		t.Errorf("WEB-2, imported after the merge: %s %v %+v", is.Status, linkRefs(is), is.Activity)
	}
}

// Only a merge into the default branch closes issues, by a closing word or by the branch; a
// merge into another base only links.
func TestSyncIssuesOtherBase(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	v := *e.p.Spec.VCS
	v.DefaultBranch = "develop"
	e.p.Spec.VCS = &v
	e.withIssues(3)
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 30, Title: "fix: a", Body: "Fixes WEB-1", HeadRef: "fix/a", HeadSHA: sha(30), BaseRef: "main", State: "open", Updated: now0},
			{Number: 31, Title: "fix: b", HeadRef: "fix/web-2", HeadSHA: sha(31), BaseRef: "main", State: "open", Updated: now0},
			{Number: 32, Title: "fix: c", Body: "Closes WEB-3", HeadRef: "fix/c", HeadSHA: sha(32), BaseRef: "develop", State: "open", Updated: now0},
		}
	})
	e.mustSync()
	e.clock.add(time.Minute)
	e.gh.Do(func(f *vcstest.Fake) { merge(f, e.clock.now(), 30, 31, 32) })
	e.mustSync()
	for n, want := range map[int]string{1: api.IssueTodo, 2: api.IssueTodo, 3: api.IssueDone} {
		if is := e.issue(n); is.Status != want || len(is.Links) != 1 {
			t.Errorf("WEB-%d: %s, want %s; links %v", n, is.Status, want, linkRefs(is))
		}
	}
}

// A project without issues is synced as before: nothing is linked or recorded.
func TestSyncWithoutIssues(t *testing.T) {
	e := newEnv(t, api.ReleaseTags)
	e.gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 1, Title: "Fixes APP-1", HeadRef: "feat/app-1", HeadSHA: sha(1), BaseRef: "main", State: "open", Updated: now0}}
	})
	e.mustSync()
	if n := e.issueEvents(); n != 0 {
		t.Errorf("issue events: %d", n)
	}
	if p := e.prs()[1]; p.Title != "Fixes APP-1" || p.Body != "" {
		t.Errorf("stored: %+v", p)
	}
}

func ptr[T any](v T) *T { return &v }
