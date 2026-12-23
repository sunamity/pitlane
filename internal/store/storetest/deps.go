package storetest

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (e *env) block(n, by int) (api.Issue, error) {
	return e.s.BlockIssue(e.ctx, org, "demo", n, "demo", by, "agent-tok")
}

func (e *env) unblock(n, by int) (api.Issue, error) {
	return e.s.UnblockIssue(e.ctx, org, "demo", n, "demo", by, "owner")
}

func (e *env) get(n int) api.Issue {
	e.t.Helper()
	is, err := e.s.Issue(e.ctx, org, "demo", n, store.ActivityPage{})
	e.must(err)
	return is
}

func depKeys(ds []api.IssueDep) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Key+":"+d.Status)
	}
	return out
}

// listKeys lists the keys of issues.list with deps (and the default open statuses).
func (e *env) listKeys(deps string) []string {
	e.t.Helper()
	statuses, _ := store.IssueStatuses("open")
	l, err := e.s.Issues(e.ctx, org, store.IssueFilter{Statuses: statuses, Deps: deps})
	e.must(err)
	var out []string
	for _, is := range l.Issues {
		out = append(out, is.Key)
	}
	slices.Sort(out)
	return out
}

// readyKeys are the keys of the issue.ready events so far.
func (e *env) readyKeys() []string {
	var out []string
	for _, ev := range e.events(api.EvIssueReady) {
		out = append(out, ev.Data["key"].(string))
	}
	return out
}

// testIssueDeps: one stored dependency shows on both issues with the other's key, title and
// status, is recorded in both activities and as events, is kept once, and is refused for itself,
// across projects, past the cap and when it would close a loop (directly or not), naming the loop.
func testIssueDeps(t *testing.T, e *env) {
	e.project()
	for _, title := range []string{"Base change", "Wait one", "Wait two", "Release"} {
		e.issue(store.IssueInput{Title: title})
	}
	is, err := e.block(2, 1)
	if err != nil || !slices.Equal(depKeys(is.BlockedBy), []string{"DEMO-1:todo"}) || is.BlockedBy[0].Title != "Base change" ||
		is.BlockedBy[0].By != "agent-tok" || is.BlockedByOpen != 1 || len(is.Blocks) != 0 || kinds(is)[len(is.Activity)-1] != api.ActBlockedBy {
		t.Fatalf("blocked: %+v %v", is, err)
	}
	if b := e.get(1); !slices.Equal(depKeys(b.Blocks), []string{"DEMO-2:todo"}) || b.Blocks[0].Title != "Wait one" || len(b.BlockedBy) != 0 ||
		b.BlockedByOpen != 0 || b.Activity[len(b.Activity)-1].Kind != api.ActBlocks || b.Activity[len(b.Activity)-1].Data["issue"] != "DEMO-2" {
		t.Fatalf("the blocker: %+v", b)
	}
	if again, err := e.block(2, 1); err != nil || len(again.Activity) != len(is.Activity) || len(again.BlockedBy) != 1 {
		t.Fatalf("again: %+v %v", again, err)
	}
	e.must2(e.block(3, 1))
	e.must2(e.block(4, 2))
	e.must2(e.block(4, 3))

	// Loops, direct and through other issues, name the loop.
	for _, c := range []struct {
		n, by int
		loop  string
	}{
		{1, 2, "DEMO-1 → DEMO-2 → DEMO-1"},
		{1, 4, "DEMO-1 → DEMO-4 → DEMO-2 → DEMO-1"},
		{2, 4, "DEMO-2 → DEMO-4 → DEMO-2"},
	} {
		_, err := e.block(c.n, c.by)
		if !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), c.loop) {
			t.Errorf("DEMO-%d blocked by DEMO-%d: %v, want the loop %s", c.n, c.by, err, c.loop)
		}
	}
	if _, err := e.block(1, 1); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("itself: %v", err)
	}
	if _, err := e.block(1, 99); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("a missing blocker: %v", err)
	}
	other := demoSpec()
	other.Project = "other"
	e.must(e.applySpec(other))
	e.issue(store.IssueInput{Project: "other", Title: "elsewhere"})
	if _, err := e.s.BlockIssue(e.ctx, org, "demo", 1, "other", 1, "agent-tok"); !api.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "same project") {
		t.Errorf("across projects: %v", err)
	}

	// The list carries both directions and filters blocked and ready issues.
	l, err := e.s.Issues(e.ctx, org, store.IssueFilter{Projects: []string{"demo"}})
	e.must(err)
	for _, is := range l.Issues {
		if is.Key == "DEMO-4" && (is.BlockedByOpen != 2 || len(is.BlockedBy) != 2) || is.Key == "DEMO-1" && len(is.Blocks) != 2 {
			t.Fatalf("a list's dependencies: %+v", is)
		}
	}
	if b, r := e.listKeys(api.DepsBlocked), e.listKeys(api.DepsReady); !slices.Equal(b, []string{"DEMO-2", "DEMO-3", "DEMO-4"}) ||
		!slices.Equal(r, []string{"DEMO-1", "OTHER-1"}) {
		t.Fatalf("blocked %v, ready %v", b, r)
	}
	if _, err := e.s.Issues(e.ctx, org, store.IssueFilter{Deps: "waiting"}); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("a bad deps filter: %v", err)
	}

	// Removing.
	if _, err := e.unblock(1, 2); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("removing a missing one: %v", err)
	}
	is, err = e.unblock(4, 3)
	if err != nil || !slices.Equal(depKeys(is.BlockedBy), []string{"DEMO-2:todo"}) || is.Activity[len(is.Activity)-1].Data["removed"] != true {
		t.Fatalf("removed: %+v %v", is, err)
	}
	if b := e.get(3); len(b.Blocks) != 0 || b.Activity[len(b.Activity)-1].Kind != api.ActBlocks {
		t.Fatalf("the blocker after the removal: %+v", b)
	}
	evs := e.events(api.EvIssueLinked)
	if len(evs) != 10 || evs[0].Data["kind"] != api.ActBlockedBy || evs[0].Data["ref"] != "DEMO-1" || evs[1].Data["kind"] != api.ActBlocks ||
		evs[1].Data["key"] != "DEMO-1" || evs[9].Data["removed"] != true {
		t.Fatalf("events: %+v", evs)
	}
	if len(e.readyKeys()) != 0 {
		t.Fatalf("ready while DEMO-2 still blocks DEMO-4: %v", e.readyKeys())
	}

	// The cap.
	e.issue(store.IssueInput{Title: "many"}) // DEMO-5
	for range api.IssueBlockersMax {
		b := e.issue(store.IssueInput{Title: "b"})
		e.must2(e.block(5, b.Number))
	}
	last := e.issue(store.IssueInput{Title: "one more"})
	if _, err := e.block(5, last.Number); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("past the cap: %v", err)
	}
}

// testIssueDepsState: blocked is derived from the blockers' statuses when read. A done or
// cancelled blocker no longer blocks (a cancelled one stays listed as cancelled), a reopened one
// blocks again, and a closed issue is never blocked. issue.ready goes for a todo issue whose last
// open blocker closed (by an update, a merged pull request or an import) or was removed, once
// per transaction, and never for one in backlog.
func testIssueDepsState(t *testing.T, e *env) {
	e.vcsProject("")
	for _, title := range []string{"a", "b", "c", "waits", "parked"} {
		e.issue(store.IssueInput{Title: title})
	}
	e.must2(e.update(5, store.IssueChange{Status: ptr(api.IssueBacklog)}, "owner"))
	for _, d := range [][2]int{{4, 1}, {4, 2}, {4, 3}, {5, 1}} {
		e.must2(e.block(d[0], d[1]))
	}
	e.must2(e.update(1, store.IssueChange{Status: ptr(api.IssueDone)}, "owner"))
	if is := e.get(4); is.BlockedByOpen != 2 || len(e.readyKeys()) != 0 {
		t.Fatalf("one of three done: %+v %v", is, e.readyKeys())
	}
	e.must2(e.update(2, store.IssueChange{Status: ptr(api.IssueCancelled)}, "owner"))
	if is := e.get(4); is.BlockedByOpen != 1 || !slices.Equal(depKeys(is.BlockedBy), []string{"DEMO-1:done", "DEMO-2:cancelled", "DEMO-3:todo"}) {
		t.Fatalf("cancelled: %+v", is.BlockedBy)
	}
	// Reopened: it blocks again.
	e.must2(e.update(2, store.IssueChange{Status: ptr(api.IssueTodo)}, "owner"))
	if is := e.get(4); is.BlockedByOpen != 2 {
		t.Fatalf("reopened: %+v", is)
	}
	// Two blockers closed by one merged pull request: one event.
	pr := api.PullRequest{Number: 9, Title: "feat: both", Body: "Fixes DEMO-2\nFixes DEMO-3", HeadRef: "feat/both", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen}
	e.putPRs("", pr)
	e.clock.Advance(time.Minute)
	merged := e.clock.Now()
	pr.State, pr.MergedAt, pr.ClosedAt, pr.MergeSHA = api.PRMerged, &merged, &merged, e.commit()
	e.putPRs("", pr)
	if is := e.get(4); is.BlockedByOpen != 0 || e.get(3).Status != api.IssueDone {
		t.Fatalf("after the merge: %+v", is)
	}
	evs := e.events(api.EvIssueReady)
	if !slices.Equal(e.readyKeys(), []string{"DEMO-4"}) || evs[0].Actor != api.VCSActor || evs[0].Data["number"] != float64(4) {
		t.Fatalf("ready events: %+v", evs)
	}
	// DEMO-5 (backlog) lost its only blocker long ago and never got an event.
	if b, r := e.listKeys(api.DepsBlocked), e.listKeys(api.DepsReady); len(b) != 0 || !slices.Equal(r, []string{"DEMO-4"}) {
		t.Fatalf("blocked %v, ready %v", b, r)
	}

	// A closed issue is never blocked.
	e.must2(e.update(3, store.IssueChange{Status: ptr(api.IssueTodo)}, "owner"))
	if is := e.get(4); is.BlockedByOpen != 1 {
		t.Fatalf("a blocker reopened: %+v", is)
	}
	e.must2(e.update(4, store.IssueChange{Status: ptr(api.IssueDone)}, "owner"))
	if is := e.get(4); is.BlockedByOpen != 0 || slices.Contains(e.listKeys(api.DepsBlocked), "DEMO-4") {
		t.Fatalf("a closed issue counted as blocked: %+v", is)
	}
	// Moving a blocked issue to in progress is allowed.
	e.must2(e.update(4, store.IssueChange{Status: ptr(api.IssueInProgress)}, "owner"))
	if is := e.get(4); is.Status != api.IssueInProgress || is.BlockedByOpen != 1 {
		t.Fatalf("in progress while blocked: %+v", is)
	}

	// Removing the last open blocker of a todo issue makes it ready; removing a closed one does not.
	e.must2(e.update(4, store.IssueChange{Status: ptr(api.IssueTodo)}, "owner"))
	before := len(e.readyKeys())
	e.must2(e.unblock(4, 1)) // done already
	if len(e.readyKeys()) != before {
		t.Fatalf("removing a done blocker: %v", e.readyKeys())
	}
	e.must2(e.unblock(4, 3))
	if got := e.readyKeys(); len(got) != before+1 || got[len(got)-1] != "DEMO-4" {
		t.Fatalf("removing the last open blocker: %v", got)
	}
	// A blocker closed by an import.
	in := api.IssueImport{Number: 40, Title: "imported", Status: api.IssueTodo, CreatedBy: "lead", CreatedAt: e.clock.Now(),
		External: api.IssueExternal{System: "tracker", ID: "x1"}}
	_, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	e.must(err)
	e.must2(e.block(4, 40))
	in.Status = api.IssueDone
	_, err = e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	e.must(err)
	if got := e.readyKeys(); len(got) != before+2 || got[len(got)-1] != "DEMO-4" {
		t.Fatalf("a blocker closed by an import: %v", got)
	}
}

// testIssueDepsConcurrent: opposite dependencies added at the same time never both pass.
func testIssueDepsConcurrent(t *testing.T, e *env) {
	e.project()
	const pairs = 20
	for range 2 * pairs {
		e.issue(store.IssueInput{Title: "t"})
	}
	var wg sync.WaitGroup
	errs := make([]error, 2*pairs)
	for i := range pairs {
		a, b := 2*i+1, 2*i+2
		wg.Add(2)
		go func() { defer wg.Done(); _, errs[2*i] = e.block(a, b) }()
		go func() { defer wg.Done(); _, errs[2*i+1] = e.block(b, a) }()
	}
	wg.Wait()
	for i := range pairs {
		ok := 0
		for _, err := range errs[2*i : 2*i+2] {
			switch {
			case err == nil:
				ok++
			case !api.IsCode(err, api.CodeConflict):
				t.Fatalf("pair %d: %v", i, err)
			}
		}
		if ok != 1 {
			t.Fatalf("pair %d: %d of two opposite dependencies passed: %v", i, ok, errs[2*i:2*i+2])
		}
	}
}

// testIssueDepsSnapshot: a list filtered as ready never shows an open blocker, and an issue's
// two dependency directions agree, while a blocker closes and reopens alongside.
func testIssueDepsSnapshot(t *testing.T, e *env) {
	e.project()
	e.issue(store.IssueInput{Title: "blocker"})
	e.issue(store.IssueInput{Title: "dependent"})
	e.must2(e.block(2, 1))
	done := make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(done); wg.Wait() }() // also when a check fails
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			st := api.IssueDone
			if i%2 == 1 {
				st = api.IssueTodo
			}
			if _, err := e.s.UpdateIssue(e.ctx, org, "demo", 1, store.IssueChange{Status: &st}, "owner"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	statuses, _ := store.IssueStatuses("open")
	for range 100 {
		l, err := e.s.Issues(e.ctx, org, store.IssueFilter{Statuses: statuses, Deps: api.DepsReady})
		if err != nil {
			t.Fatal(err)
		}
		for _, is := range l.Issues {
			if is.BlockedByOpen != 0 {
				t.Fatalf("%s listed as ready with %d open blockers", is.Key, is.BlockedByOpen)
			}
		}
		dep, blocker := e.get(2), e.get(1)
		if open := api.IssueOpen(blocker.Status); len(dep.BlockedBy) != 1 || (dep.BlockedByOpen == 1) != api.IssueOpen(dep.BlockedBy[0].Status) {
			t.Fatalf("dependent disagrees with itself: %+v (blocker open now: %v)", dep, open)
		}
	}
}

func (e *env) must2(_ api.Issue, err error) {
	e.t.Helper()
	e.must(err)
}
