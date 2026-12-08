package storetest

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (e *env) applySpec(spec api.ProjectSpec) error {
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	return err
}

func (e *env) issue(in store.IssueInput) api.Issue {
	e.t.Helper()
	in.Project = or(in.Project, "demo")
	in.Actor = or(in.Actor, "agent-tok")
	is, err := e.s.CreateIssue(e.ctx, org, in)
	e.must(err)
	return is
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (e *env) update(n int, ch store.IssueChange, actor string) (api.Issue, error) {
	return e.s.UpdateIssue(e.ctx, org, "demo", n, ch, actor)
}

func ptr[T any](v T) *T { return &v }

func kinds(is api.Issue) []string {
	var out []string
	for _, a := range is.Activity {
		out = append(out, a.Kind)
	}
	return out
}

// testIssues: issues are numbered per project from 1 with the project's key, take defaults,
// record one activity entry per changed field, close and reopen with their status, refuse an
// update against an older revision, take comments, and are listed by status group, priority and
// age, with filters; events carry no text and never wake lease polls.
func testIssues(t *testing.T, e *env) {
	e.project()
	sched := e.s.SchedChanges()
	a := e.issue(store.IssueInput{Title: "  Dark mode toggle  ", Body: "**secret plan**", Labels: []string{"ui", "UI", " web "}})
	select {
	case <-sched:
		t.Fatal("an issue woke lease polls")
	default:
	}
	if a.Key != "DEMO-1" || a.Number != 1 || a.Title != "Dark mode toggle" || a.Status != api.IssueTodo || a.Priority != api.PriorityNone ||
		!slices.Equal(a.Labels, []string{"ui", "web"}) || a.Assignee != nil || a.CreatedBy != "agent-tok" || a.Revision != 1 || a.ClosedAt != nil ||
		a.Notice == "" || !slices.Equal(kinds(a), []string{api.ActCreated}) || a.Activity[0].Seq != 1 || len(a.Links) != 0 {
		t.Fatalf("created: %+v", a)
	}
	b := e.issue(store.IssueInput{Title: "Crash on login", Status: api.IssueInProgress, Priority: api.PriorityUrgent,
		Assignee: &api.Assignee{Kind: api.AssignAgent, Agent: "coder", Session: "s1"}})
	c := e.issue(store.IssueInput{Title: "Old idea", Status: api.IssueBacklog, Priority: api.PriorityLow})
	if b.Key != "DEMO-2" || c.Key != "DEMO-3" {
		t.Fatalf("numbers: %s %s", b.Key, c.Key)
	}
	for _, bad := range []store.IssueInput{
		{Title: ""}, {Title: "two\nlines"}, {Title: strings.Repeat("x", api.IssueTitleMax+1)}, {Title: "t", Status: "doing"},
		{Title: "t", Priority: "p0"}, {Title: "t", Labels: []string{strings.Repeat("l", api.IssueLabelMax+1)}},
		{Title: "t", Assignee: &api.Assignee{Kind: "robot"}}, {Title: "t", Assignee: &api.Assignee{Kind: api.AssignPerson}},
	} {
		if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "demo", Title: bad.Title, Status: bad.Status, Priority: bad.Priority,
			Labels: bad.Labels, Assignee: bad.Assignee, Actor: "agent-tok"}); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "demo", Title: "t", Body: strings.Repeat("b", api.IssueBodyMax+1), Actor: "x"}); !api.IsCode(err, api.CodeTooLarge) {
		t.Errorf("a long body: %v", err)
	}
	if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "nope", Title: "t", Actor: "x"}); !api.IsCode(err, api.CodeUnknownProject) {
		t.Errorf("unknown project: %v", err)
	}

	// One entry per changed field; unchanged fields record nothing.
	e.clock.Advance(time.Minute)
	u, err := e.update(1, store.IssueChange{Title: ptr("Dark mode toggle"), Status: ptr(api.IssueDone), Priority: ptr(api.PriorityHigh),
		AddLabels: []string{"a11y", "Web"}, RemoveLabels: []string{"UI"}, SetAssignee: true, Assignee: &api.Assignee{Kind: api.AssignPerson, Name: "dev@example.com"},
		Body: ptr("new body")}, "owner")
	e.must(err)
	if !slices.Equal(kinds(u), []string{api.ActCreated, api.ActBodyEdited, api.ActStatus, api.ActPriority, api.ActLabels, api.ActAssignee}) ||
		u.Revision != 2 || u.Status != api.IssueDone || u.ClosedAt == nil || !u.ClosedAt.Equal(e.clock.Now()) || !slices.Equal(u.Labels, []string{"web", "a11y"}) ||
		u.Assignee.Name != "dev@example.com" || !u.UpdatedAt.Equal(e.clock.Now()) || u.Body != "new body" {
		t.Fatalf("updated: %+v", u)
	}
	st := u.Activity[2]
	if st.By != "owner" || st.Data["from"] != api.IssueTodo || st.Data["to"] != api.IssueDone || u.Activity[1].Data != nil {
		t.Fatalf("status entry: %+v, body %+v", st, u.Activity[1])
	}
	if l := u.Activity[4].Data; len(l["added"].([]any)) != 1 || l["added"].([]any)[0] != "a11y" || l["removed"].([]any)[0] != "ui" {
		t.Fatalf("labels entry: %+v", l)
	}
	// Nothing changed: no entry, no new revision.
	if same, err := e.update(1, store.IssueChange{Status: ptr(api.IssueDone), Labels: &[]string{"WEB", "a11y"}}, "owner"); err != nil || same.Revision != 2 || len(same.Activity) != 6 {
		t.Fatalf("no change: %+v %v", same, err)
	}
	// done -> cancelled keeps closed_at; reopening clears it.
	closed := *u.ClosedAt
	e.clock.Advance(time.Minute)
	if u, err = e.update(1, store.IssueChange{Status: ptr(api.IssueCancelled)}, "owner"); err != nil || !u.ClosedAt.Equal(closed) {
		t.Fatalf("cancelled: %+v %v", u.ClosedAt, err)
	}
	if u, err = e.update(1, store.IssueChange{Status: ptr(api.IssueInReview), SetAssignee: true}, "owner"); err != nil || u.ClosedAt != nil || u.Assignee != nil {
		t.Fatalf("reopened: %+v %v", u, err)
	}
	// Lost updates.
	if _, err := e.update(1, store.IssueChange{Title: ptr("x"), Revision: 2}, "agent-tok"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("an older revision: %v", err)
	}
	if u, err = e.update(1, store.IssueChange{Title: ptr("Dark mode"), Revision: u.Revision}, "agent-tok"); err != nil || u.Title != "Dark mode" {
		t.Fatalf("the current revision: %+v %v", u, err)
	}
	for _, bad := range []store.IssueChange{{Status: ptr("")}, {Title: ptr(" ")}, {Priority: ptr("p1")}, {AddLabels: []string{"a\tb"}}} {
		if _, err := e.update(1, bad, "owner"); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := e.update(99, store.IssueChange{Title: ptr("x")}, "owner"); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("no such issue: %v", err)
	}

	// Comments.
	cm, err := e.s.CommentIssue(e.ctx, org, "demo", 2, "Reproduced on **mbp-alice**", "dev@example.com")
	e.must(err)
	if cm.Kind != api.ActComment || cm.By != "dev@example.com" || cm.Body != "Reproduced on **mbp-alice**" || cm.Seq != 2 {
		t.Fatalf("comment: %+v", cm)
	}
	if _, err := e.s.CommentIssue(e.ctx, org, "demo", 2, "  ", "x"); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("an empty comment: %v", err)
	}
	if got, _ := e.s.Issue(e.ctx, org, "demo", 2, store.ActivityPage{}); got.Comments != 1 || got.Activity[1].Body != cm.Body {
		t.Fatalf("after a comment: %+v", got)
	}

	// Lists: in_review first, then in_progress, todo, backlog; then urgent first; closed only
	// when asked.
	e.issue(store.IssueInput{Title: "Second todo", Priority: api.PriorityUrgent, Labels: []string{"web"}})
	list := func(f store.IssueFilter) []string {
		t.Helper()
		is, err := e.s.Issues(e.ctx, org, f)
		e.must(err)
		var keys []string
		for _, i := range is.Issues {
			if i.Body != "" || i.Activity != nil {
				t.Fatalf("a list carries the body or activity: %+v", i)
			}
			keys = append(keys, i.Key)
		}
		return keys
	}
	open, _ := store.IssueStatuses("open")
	if got := list(store.IssueFilter{Statuses: open}); !slices.Equal(got, []string{"DEMO-1", "DEMO-2", "DEMO-4", "DEMO-3"}) {
		t.Fatalf("open: %v", got)
	}
	if _, err := e.update(3, store.IssueChange{Status: ptr(api.IssueDone)}, "owner"); err != nil {
		t.Fatal(err)
	}
	closedOnly, _ := store.IssueStatuses("closed")
	for _, c := range []struct {
		f    store.IssueFilter
		want []string
	}{
		{store.IssueFilter{Statuses: closedOnly}, []string{"DEMO-3"}},
		{store.IssueFilter{}, []string{"DEMO-1", "DEMO-2", "DEMO-4", "DEMO-3"}},
		{store.IssueFilter{Labels: []string{"WEB"}}, []string{"DEMO-1", "DEMO-4"}},
		{store.IssueFilter{Labels: []string{"web", "a11y"}}, []string{"DEMO-1"}},
		{store.IssueFilter{Priorities: []string{api.PriorityUrgent}}, []string{"DEMO-2", "DEMO-4"}},
		{store.IssueFilter{Assignee: "agent:CODER"}, []string{"DEMO-2"}},
		{store.IssueFilter{Assignee: "none"}, []string{"DEMO-1", "DEMO-4", "DEMO-3"}},
		{store.IssueFilter{Assignee: "nobody@example.com"}, nil},
		{store.IssueFilter{Q: "demo-2"}, []string{"DEMO-2"}},
		{store.IssueFilter{Q: "dark A11Y"}, []string{"DEMO-1"}},
		{store.IssueFilter{Projects: []string{}}, nil},
		{store.IssueFilter{Projects: []string{"demo"}, Limit: 2}, []string{"DEMO-1", "DEMO-2"}},
	} {
		if got := list(c.f); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.f, got, c.want)
		}
	}

	// Events: what happened to which issue, never its text.
	evs := e.events(api.EvIssueCreated, api.EvIssueUpdated, api.EvIssueCommented)
	if len(evs) != 10 || evs[0].Type != api.EvIssueCreated || evs[0].Data["key"] != "DEMO-1" || evs[0].Actor != "agent-tok" || evs[0].Project != "demo" {
		t.Fatalf("events: %+v", evs)
	}
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		for _, text := range []string{"Dark", "secret", "mbp-alice", "a11y", "Crash"} {
			if strings.Contains(string(b), text) {
				t.Errorf("event %s carries %q: %s", ev.Type, text, b)
			}
		}
	}
}

// testIssueKeys: a project's key is issues.key or derived from its name, claimed by its first
// issue; once claimed it cannot change (dry runs and rollbacks too), and no other project may
// take it.
func testIssueKeys(t *testing.T, e *env) {
	spec := demoSpec()
	spec.Project = "web-app"
	e.must(e.applySpec(spec))
	is := e.issue(store.IssueInput{Project: "web-app", Title: "first"})
	if is.Key != "WEBAPP-1" {
		t.Fatalf("derived key: %s", is.Key)
	}
	if p, err := e.s.IssueProject(e.ctx, org, "WEBAPP"); err != nil || p != "web-app" {
		t.Fatalf("IssueProject: %q %v", p, err)
	}
	if _, err := e.s.IssueProject(e.ctx, org, "NOPE"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	// The same key, given explicitly: no change.
	spec.Issues = &api.IssuesSpec{Key: "WEBAPP", Expose: api.ScopeRead}
	e.must(e.applySpec(spec))
	spec.Issues.Key = "WEB"
	if err := e.applySpec(spec); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("changing a claimed key: %v", err)
	}
	if _, err := e.s.ApplyProject(e.ctx, org, spec, true, "admin"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a dry run changing a claimed key: %v", err)
	}
	spec.Issues = nil
	e.must(e.applySpec(spec)) // v3: derived again
	if _, err := e.s.RollbackProject(e.ctx, org, "web-app", 1, "admin"); err != nil {
		t.Fatalf("a rollback keeping the key: %v", err)
	}

	// Another project: a derived key that collides is refused at its first issue, an explicit
	// one already at apply; a free explicit one works.
	other := demoSpec()
	other.Project = "webapp"
	e.must(e.applySpec(other))
	if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "webapp", Title: "t", Actor: "x"}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a colliding derived key: %v", err)
	}
	other.Issues = &api.IssuesSpec{Key: "WEBAPP"}
	if err := e.applySpec(other); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("another project's key: %v", err)
	}
	other.Issues.Key = "APP2"
	e.must(e.applySpec(other))
	if is := e.issue(store.IssueInput{Project: "webapp", Title: "t"}); is.Key != "APP2-1" {
		t.Fatalf("explicit key: %s", is.Key)
	}
	// A name that gives no key.
	short := demoSpec()
	short.Project = "x"
	e.must(e.applySpec(short))
	if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "x", Title: "t", Actor: "x"}); !api.IsCode(err, api.CodeInvalidSpec) {
		t.Fatalf("no key: %v", err)
	}
	for _, bad := range []string{"W", "1WEB", "web", "WEB-1", "ABCDEFGHIJK"} {
		short.Issues = &api.IssuesSpec{Key: bad}
		if err := e.applySpec(short); !api.IsCode(err, api.CodeInvalidSpec) {
			t.Errorf("key %q: %v", bad, err)
		}
	}
	short.Issues = &api.IssuesSpec{Expose: api.ScopeAdmin}
	if err := e.applySpec(short); !api.IsCode(err, api.CodeInvalidSpec) {
		t.Errorf("expose admin: %v", err)
	}

	// An explicit issues.key is reserved from the apply on: another project's derived key may not
	// claim it first, nor another explicit one name it.
	named := demoSpec()
	named.Project, named.Issues = "web", &api.IssuesSpec{Key: "SHOP"}
	e.must(e.applySpec(named))
	derived := demoSpec()
	derived.Project = "shop"
	e.must(e.applySpec(derived))
	if _, err := e.s.CreateIssue(e.ctx, org, store.IssueInput{Project: "shop", Title: "t", Actor: "x"}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a derived key another project names: %v", err)
	}
	again := demoSpec()
	again.Project, again.Issues = "store", &api.IssuesSpec{Key: "SHOP"}
	if err := e.applySpec(again); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("an explicit key another project names: %v", err)
	}
	if is := e.issue(store.IssueInput{Project: "web", Title: "t"}); is.Key != "SHOP-1" {
		t.Fatalf("the project that names the key: %s", is.Key)
	}
	e.must(e.applySpec(named)) // unchanged: its own key
}

// testIssuePaging: lists come a page at a time in the list's order, every issue once, each page
// with only its own issues' links; issues.get returns the latest activity and earlier pages on
// request.
func testIssuePaging(t *testing.T, e *env) {
	e.project()
	for i, st := range []string{api.IssueTodo, api.IssueInReview, api.IssueTodo, api.IssueBacklog, api.IssueDone, api.IssueTodo, api.IssueInProgress} {
		e.clock.Advance(time.Minute)
		e.issue(store.IssueInput{Title: fmt.Sprintf("issue %d", i+1), Status: st, Priority: api.IssuePriorities[i%len(api.IssuePriorities)]})
	}
	_, err := e.s.LinkIssue(e.ctx, org, "demo", 6, api.IssueLink{Kind: api.LinkPR, Ref: "6", By: "x"})
	e.must(err)
	whole, err := e.s.Issues(e.ctx, org, store.IssueFilter{})
	e.must(err)
	if len(whole.Issues) != 7 || whole.Next != "" {
		t.Fatalf("one page: %+v", whole)
	}
	var paged []string
	var cursor *store.IssueCursor
	for pages := 0; ; pages++ {
		page, err := e.s.Issues(e.ctx, org, store.IssueFilter{Limit: 3, Cursor: cursor})
		e.must(err)
		for _, is := range page.Issues {
			paged = append(paged, is.Key)
			if (len(is.Links) == 1) != (is.Number == 6) {
				t.Fatalf("%s's links: %+v", is.Key, is.Links)
			}
		}
		if page.Next == "" {
			if pages != 2 || len(page.Issues) != 1 {
				t.Fatalf("pages: %d, last %d", pages, len(page.Issues))
			}
			break
		}
		c, err := store.ParseIssueCursor(page.Next)
		e.must(err)
		cursor = &c
	}
	var want []string
	for _, is := range whole.Issues {
		want = append(want, is.Key)
	}
	if !slices.Equal(paged, want) {
		t.Fatalf("paged %v, whole %v", paged, want)
	}
	if _, err := store.ParseIssueCursor("not-a-cursor"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("a bad cursor: %v", err)
	}
	if page, _ := e.s.Issues(e.ctx, org, store.IssueFilter{Limit: 10000}); len(page.Issues) != 7 {
		t.Fatalf("a large limit: %d", len(page.Issues))
	}

	// Activity: the latest entries, then earlier ones before the first seq.
	for i := range 4 {
		_, err := e.s.CommentIssue(e.ctx, org, "demo", 1, fmt.Sprintf("comment %d", i+1), "x")
		e.must(err)
	}
	seqs := func(page store.ActivityPage) ([]int, bool) {
		is, err := e.s.Issue(e.ctx, org, "demo", 1, page)
		e.must(err)
		var out []int
		for _, a := range is.Activity {
			out = append(out, a.Seq)
		}
		return out, is.EarlierActivity
	}
	if got, more := seqs(store.ActivityPage{}); !slices.Equal(got, []int{1, 2, 3, 4, 5}) || more {
		t.Fatalf("all activity: %v %v", got, more)
	}
	if got, more := seqs(store.ActivityPage{Limit: 2}); !slices.Equal(got, []int{4, 5}) || !more {
		t.Fatalf("the latest: %v %v", got, more)
	}
	if got, more := seqs(store.ActivityPage{Limit: 2, Before: 4}); !slices.Equal(got, []int{2, 3}) || !more {
		t.Fatalf("earlier: %v %v", got, more)
	}
	if got, more := seqs(store.ActivityPage{Limit: 2, Before: 2}); !slices.Equal(got, []int{1}) || more {
		t.Fatalf("the first: %v %v", got, more)
	}
}

// testIssueLinks: links to pull requests, branches, the project's jobs and approvals, normalized,
// unique per kind and ref, recorded in the activity; unlinking a missing one is not_found.
func testIssueLinks(t *testing.T, e *env) {
	e.project()
	e.issue(store.IssueInput{Title: "t"})
	link := func(kind, ref string) (api.IssueLink, error) {
		return e.s.LinkIssue(e.ctx, org, "demo", 1, api.IssueLink{Kind: kind, Ref: ref, By: "agent-tok"})
	}
	l, err := link(api.LinkPR, "1941")
	if err != nil || l.Ref != "pr:1941" || l.Source != api.LinkManual || l.By != "agent-tok" {
		t.Fatalf("pr: %+v %v", l, err)
	}
	if again, err := link(api.LinkPR, "pr:1941"); err != nil || !again.CreatedAt.Equal(l.CreatedAt) {
		t.Fatalf("again: %+v %v", again, err)
	}
	if l, err = link(api.LinkBranch, "agent/dark-mode"); err != nil || l.Ref != "branch:agent/dark-mode" {
		t.Fatalf("branch: %+v %v", l, err)
	}
	j := e.submit("unit")
	if _, err := e.s.LinkIssue(e.ctx, org, "demo", 1, api.IssueLink{Kind: api.LinkJob, Ref: j.ID, Source: api.LinkAuto, By: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := link(api.LinkApproval, "branch:agent/dark-mode"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"pr", "x"}, {"branch", "a b"}, {"approval", "issue:1"}, {"commit", "abc"}} {
		if _, err := link(bad[0], bad[1]); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if _, err := link(api.LinkJob, "jnope"); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("an unknown job: %v", err)
	}
	is, err := e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{})
	e.must(err)
	if len(is.Links) != 4 || is.Links[2].Kind != api.LinkJob || is.Links[2].Source != api.LinkAuto ||
		!slices.Equal(kinds(is), []string{api.ActCreated, api.ActLinked, api.ActLinked, api.ActLinked, api.ActLinked}) {
		t.Fatalf("links: %+v %v", is.Links, kinds(is))
	}
	if ls, _ := e.s.Issues(e.ctx, org, store.IssueFilter{}); len(ls.Issues[0].Links) != 4 {
		t.Fatalf("a list's links: %+v", ls.Issues)
	}
	e.must(e.s.UnlinkIssue(e.ctx, org, "demo", 1, api.LinkPR, "1941", "owner"))
	if err := e.s.UnlinkIssue(e.ctx, org, "demo", 1, api.LinkPR, "1941", "owner"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unlinking again: %v", err)
	}
	is, _ = e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{})
	if len(is.Links) != 3 || is.Activity[len(is.Activity)-1].Kind != api.ActUnlinked {
		t.Fatalf("after unlink: %+v", is)
	}
	if evs := e.events(api.EvIssueLinked); len(evs) != 5 || evs[4].Data["removed"] != true || evs[0].Data["kind"] != api.LinkPR {
		t.Fatalf("events: %+v", evs)
	}
}

// testIssueAttachments: an issue's attachments share the approvals' store and limits, belong to
// its body (round 0) or a comment (its seq), are deleted by their uploader at any time, and never
// make an approval.
func testIssueAttachments(t *testing.T, e *env) {
	e.project()
	e.issue(store.IssueInput{Title: "t"})
	cm, err := e.s.CommentIssue(e.ctx, org, "demo", 1, "see screenshot", "agent-tok")
	e.must(err)
	shot := func(round int, size int64) (api.Attachment, error) {
		return e.s.AttachIssue(e.ctx, org, api.Attachment{Project: "demo", Subject: api.IssueSubject(1), Round: round, Kind: api.AttachImage,
			ContentType: "image/png", Size: size, File: "f-" + e.commit()[32:], UploadedBy: "agent-tok"}, store.AttachLimits{Project: 1000})
	}
	body, err := shot(0, 100)
	e.must(err)
	onComment, err := shot(cm.Seq, 100)
	e.must(err)
	if body.Round != 0 || onComment.Round != cm.Seq || body.Subject != "issue:1" {
		t.Fatalf("attached: %+v %+v", body, onComment)
	}
	for _, round := range []int{1, 99} { // the created entry; no entry
		if _, err := shot(round, 1); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("round %d: %v", round, err)
		}
	}
	if _, err := shot(0, 900); !api.IsCode(err, api.CodeTooLarge) {
		t.Errorf("past the project's cap: %v", err)
	}
	if _, err := e.s.AttachIssue(e.ctx, org, api.Attachment{Project: "demo", Subject: api.IssueSubject(7), Kind: api.AttachPreview,
		URL: "https://preview.example.com", UploadedBy: "x"}, store.AttachLimits{}); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("no such issue: %v", err)
	}
	// An approval never takes an issue's subject.
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: api.IssueSubject(1), Kind: api.AttachPreview,
		URL: "https://preview.example.com", UploadedBy: "x"}, store.AttachLimits{}, ""); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("approvals.attach to an issue: %v", err)
	}
	if _, err := e.s.Approval(e.ctx, org, "demo", "issue:1"); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("an approval of an issue: %v", err)
	}
	is, err := e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{})
	e.must(err)
	if len(is.Attachments) != 2 || is.Attachments[0].ID != body.ID || is.Attachments[1].ID != onComment.ID {
		t.Fatalf("issue attachments: %+v", is.Attachments)
	}
	if got, err := e.s.AttachmentByID(e.ctx, org, body.ID); err != nil || got.Subject != "issue:1" {
		t.Fatalf("by id: %+v %v", got, err)
	}
	if files, _ := e.s.AttachmentFiles(e.ctx, org); !files["demo"][body.File] {
		t.Fatalf("files: %v", files)
	}
	// openOnly applies to approvals' rounds only.
	if _, err := e.s.DeleteAttachment(e.ctx, org, body.ID, "agent-tok", true); err != nil {
		t.Fatal(err)
	}
	if files, n, err := e.s.PurgeApprovals(e.ctx, org, e.clock.Now().Add(time.Hour)); err != nil || n != 0 || len(files) != 0 {
		t.Fatalf("approval retention touched an issue: %v %d %v", files, n, err)
	}
	is, _ = e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{})
	if len(is.Attachments) != 1 {
		t.Fatalf("after delete: %+v", is.Attachments)
	}
	evs := e.events(api.EvAttachmentAdded, api.EvAttachmentDeleted)
	if len(evs) != 3 || evs[0].Data["issue"] != "DEMO-1" || evs[2].Type != api.EvAttachmentDeleted || evs[2].Data["uploaded_by"] != "agent-tok" {
		t.Fatalf("events: %+v", evs)
	}
}

// testIssueImport: an import keeps the given number, author, dates and comments, moves the next
// number past it, refuses a number another issue has, and a second identical import changes
// nothing.
func testIssueImport(t *testing.T, e *env) {
	e.project()
	created := e.clock.Now().Add(-48 * time.Hour)
	closed := created.Add(time.Hour)
	in := api.IssueImport{Number: 12, Title: "Imported", Body: "from elsewhere", Status: api.IssueDone, Priority: api.PriorityHigh, Labels: []string{"bug"},
		Assignee: &api.Assignee{Kind: api.AssignPerson, Name: "dev@example.com"}, CreatedBy: "lead@example.com", CreatedAt: created, ClosedAt: &closed,
		External: api.IssueExternal{System: "tracker", ID: "abc-123", URL: "https://tracker.example.com/WEB-12"},
		Comments: []api.ImportComment{{ExternalID: "c1", By: "dev@example.com", At: created.Add(time.Minute), Body: "first"}}}
	res, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	e.must(err)
	is := res.Issue
	if !res.Created || res.Comments != 1 || is.Key != "DEMO-12" || is.CreatedBy != "lead@example.com" || !is.CreatedAt.Equal(created) ||
		!is.ClosedAt.Equal(closed) || is.External.ID != "abc-123" || is.Comments != 1 || !slices.Equal(kinds(is), []string{api.ActCreated, api.ActComment}) ||
		is.Activity[0].By != "lead@example.com" || is.Activity[1].ExternalID != "c1" || !is.Activity[1].At.Equal(created.Add(time.Minute)) {
		t.Fatalf("imported: %+v", res)
	}
	before := len(e.events())
	again, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	if err != nil || again.Created || again.Comments != 0 || len(again.Fields) != 0 || again.Issue.Revision != is.Revision || len(again.Issue.Activity) != 2 ||
		len(e.events()) != before {
		t.Fatalf("an identical import: %+v %v", again, err)
	}
	// A new comment and a changed status.
	in.Comments = append(in.Comments, api.ImportComment{ExternalID: "c2", By: "lead@example.com", At: created.Add(2 * time.Minute), Body: "second"})
	in.Status, in.ClosedAt = api.IssueTodo, nil
	again, err = e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	if err != nil || again.Comments != 1 || again.Issue.Status != api.IssueTodo || again.Issue.ClosedAt != nil || again.Issue.Revision != 2 ||
		!slices.Equal(again.Fields, []string{api.ActStatus}) {
		t.Fatalf("an import with changes: %+v %v", again, err)
	}
	if next := e.issue(store.IssueInput{Title: "new"}); next.Key != "DEMO-13" {
		t.Fatalf("after an import: %s", next.Key)
	}
	in.External.ID, in.Number = "other", 13
	if _, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a taken number: %v", err)
	}
	in.External.ID, in.Number = "abc-123", 5
	if _, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("another number for the same issue: %v", err)
	}
	in.External.ID, in.Number = "low", 2
	if res, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); err != nil || res.Issue.Key != "DEMO-2" {
		t.Fatalf("a free lower number: %+v %v", res, err)
	}
	if next := e.issue(store.IssueInput{Title: "new"}); next.Key != "DEMO-14" {
		t.Fatalf("numbers are never reused: %s", next.Key)
	}
	// Numbers stop at api.IssueNumberMax, so the next one never overflows.
	for _, n := range []int{api.IssueNumberMax + 1, math.MaxInt64, math.MaxInt64 - 1} {
		in.External.ID, in.Number = fmt.Sprint("big", n), n
		if _, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("number %d: %v", n, err)
		}
	}
	in.External.ID, in.Number = "max", api.IssueNumberMax
	if res, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); err != nil || res.Issue.Number != api.IssueNumberMax {
		t.Fatalf("the highest number: %+v %v", res.Issue.Key, err)
	}
	if next := e.issue(store.IssueInput{Title: "after the highest"}); next.Number != api.IssueNumberMax+1 {
		t.Fatalf("after the highest: %s", next.Key)
	}
	in.External.ID, in.Number = "free", 0
	if res, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer"); err != nil || res.Issue.Number != api.IssueNumberMax+2 {
		t.Fatalf("a create after the highest collides: %+v %v", res.Issue.Key, err)
	}
	for _, bad := range []api.IssueImport{{Title: "t", CreatedBy: "x", CreatedAt: created}, {Title: "t", CreatedAt: created, External: in.External},
		{Title: "t", CreatedBy: "x", External: in.External}} {
		if _, err := e.s.ImportIssue(e.ctx, org, "demo", bad, "importer"); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

// testIssueReimport: a re-import overwrites only the fields the source changed since the last
// import; what was changed in Pitlane since stays, and an issue Pitlane closed stays closed
// unless the source changes its state.
func testIssueReimport(t *testing.T, e *env) {
	e.project()
	created := e.clock.Now().Add(-48 * time.Hour)
	in := api.IssueImport{Number: 7, Title: "Imported", Body: "body", Status: api.IssueTodo, Priority: api.PriorityLow, Labels: []string{"bug"},
		Assignee: &api.Assignee{Kind: api.AssignPerson, Name: "dev-a@example.com"}, CreatedBy: "dev-a@example.com", CreatedAt: created,
		External: api.IssueExternal{System: "tracker", ID: "x7"}}
	_, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	e.must(err)
	title, done, high := "Renamed in Pitlane", api.IssueDone, api.PriorityHigh
	changed, err := e.update(7, store.IssueChange{Title: &title, Status: &done, Priority: &high, Labels: &[]string{"bug", "ui"}, SetAssignee: true}, "dev-b")
	e.must(err)

	// The source as it was: nothing changes.
	again, err := e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	is := again.Issue
	if err != nil || len(again.Fields) != 0 || is.Revision != changed.Revision || is.Title != title || is.Status != api.IssueDone || is.ClosedAt == nil ||
		is.Priority != api.PriorityHigh || strings.Join(is.Labels, ",") != "bug,ui" || is.Assignee != nil {
		t.Fatalf("a re-import of an unchanged source: %+v %v", again, err)
	}
	// The source changes its priority and the order of its labels: only the priority follows.
	in.Priority, in.Labels = api.PriorityUrgent, []string{"BUG"}
	again, err = e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	is = again.Issue
	if err != nil || !slices.Equal(again.Fields, []string{api.ActPriority}) || is.Priority != api.PriorityUrgent || is.Title != title ||
		is.Status != api.IssueDone || strings.Join(is.Labels, ",") != "bug,ui" {
		t.Fatalf("a source priority change: %+v %v", again, err)
	}
	// The source moves on (in progress): that reopens the issue Pitlane closed.
	in.Status = api.IssueInProgress
	again, err = e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	if is = again.Issue; err != nil || !slices.Equal(again.Fields, []string{api.ActStatus}) || is.Status != api.IssueInProgress || is.ClosedAt != nil {
		t.Fatalf("a source status change: %+v %v", again, err)
	}
	// The source closes it with its own time; title, labels and assignee change at the source.
	closed := created.Add(time.Hour)
	in.Status, in.ClosedAt, in.Title, in.Labels, in.Assignee = api.IssueCancelled, &closed, "Renamed at the source", []string{"ops"}, nil
	again, err = e.s.ImportIssue(e.ctx, org, "demo", in, "importer")
	if is = again.Issue; err != nil || is.Status != api.IssueCancelled || is.ClosedAt == nil || !is.ClosedAt.Equal(closed) ||
		is.Title != "Renamed at the source" || strings.Join(is.Labels, ",") != "ops" || is.Assignee != nil {
		t.Fatalf("source changes: %+v %v", again, err)
	}
}

// testIssueApprovals: the approval of a linked pull request or branch shows as a derived link when
// the issue is read, never stored (no activity, not in lists); a draft does not; a stored
// approval link is not repeated.
func testIssueApprovals(t *testing.T, e *env) {
	e.vcsProject("")
	e.issue(store.IssueInput{Title: "t"})
	e.putPRs("", api.PullRequest{Number: 7, Title: "feat: a", HeadRef: "feat/a", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen})
	_, err := e.s.LinkIssue(e.ctx, org, "demo", 1, api.IssueLink{Kind: api.LinkPR, Ref: "7", By: "agent-tok"})
	e.must(err)
	e.attach("pr:7", api.AttachImage, api.VariantLight, "agent-tok", 100)
	if is, _ := e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{}); len(is.Links) != 1 {
		t.Fatalf("a draft approval shows: %+v", is.Links)
	}
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:7", Summary: "look", Actor: "agent-tok"})
	e.must(err)
	is, err := e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{})
	e.must(err)
	if len(is.Links) != 2 || is.Links[1].Kind != api.LinkApproval || is.Links[1].Ref != "pr:7" || !is.Links[1].Derived ||
		is.Links[1].Source != api.LinkAuto || is.Links[0].Derived || len(is.Activity) != 2 {
		t.Fatalf("derived approval link: %+v %v", is.Links, kinds(is))
	}
	if ls, _ := e.s.Issues(e.ctx, org, store.IssueFilter{}); len(ls.Issues) != 1 || len(ls.Issues[0].Links) != 1 {
		t.Fatalf("a list shows derived links: %+v", ls)
	}
	if err := e.s.UnlinkIssue(e.ctx, org, "demo", 1, api.LinkApproval, "pr:7", "owner"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unlinking a derived link: %v", err)
	}
	_, err = e.s.LinkIssue(e.ctx, org, "demo", 1, api.IssueLink{Kind: api.LinkApproval, Ref: "pr:7", By: "agent-tok"})
	e.must(err)
	if is, _ = e.s.Issue(e.ctx, org, "demo", 1, store.ActivityPage{}); len(is.Links) != 2 || is.Links[1].Derived {
		t.Fatalf("a stored approval link repeated: %+v", is.Links)
	}
}

// testIssueMentions: a sync's pull requests link the issues they mention, once, and close those
// they close when the sync sees them merge; the events name the issue and the pull request, never
// text.
func testIssueMentions(t *testing.T, e *env) {
	e.vcsProject("")
	e.issue(store.IssueInput{Title: "secret title"})
	e.issue(store.IssueInput{Title: "t2"})
	pr := api.PullRequest{Number: 7, Title: "feat: a", Body: "Fixes DEMO-1, see DEMO-2 and DEMO-3", HeadRef: "feat/a", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen}
	e.putPRs("", pr)
	e.putPRs("", pr)
	get := func(n int) api.Issue {
		is, err := e.s.Issue(e.ctx, org, "demo", n, store.ActivityPage{})
		e.must(err)
		return is
	}
	if is1, is2 := get(1), get(2); len(is1.Links) != 1 || is1.Links[0].By != api.VCSActor || is1.Links[0].Source != api.LinkAuto ||
		len(is2.Links) != 1 || is1.Status != api.IssueTodo || len(is1.Activity) != 2 {
		t.Fatalf("links: %+v %+v", is1, is2)
	}
	if prs, _ := e.s.PullRequests(e.ctx, org, "demo", workRepo); len(prs) != 1 || prs[0].Body != "" {
		t.Fatalf("the body was stored: %+v", prs)
	}
	e.clock.Advance(time.Minute)
	merged := e.clock.Now()
	pr.State, pr.MergedAt, pr.ClosedAt, pr.MergeSHA = api.PRMerged, &merged, &merged, e.commit()
	e.putPRs("", pr)
	e.putPRs("", pr)
	is1 := get(1)
	if is1.Status != api.IssueDone || is1.ClosedAt == nil || is1.Revision != 2 ||
		!slices.Equal(kinds(is1), []string{api.ActCreated, api.ActLinked, api.ActStatus, api.ActClosedBy}) {
		t.Fatalf("closed: %+v %v", is1, kinds(is1))
	}
	if is2 := get(2); is2.Status != api.IssueTodo || len(is2.Activity) != 2 {
		t.Fatalf("a plain mention closed: %+v", is2)
	}
	// Lists filter and sort it by its new status (the store's index of it is kept up to date).
	list := func(status string) []string {
		statuses, err := store.IssueStatuses(status)
		e.must(err)
		l, err := e.s.Issues(e.ctx, org, store.IssueFilter{Statuses: statuses})
		e.must(err)
		var keys []string
		for _, is := range l.Issues {
			keys = append(keys, is.Key)
		}
		return keys
	}
	if open, closed, done, all := list("open"), list("closed"), list(api.IssueDone), list("all"); !slices.Equal(open, []string{"DEMO-2"}) ||
		!slices.Equal(closed, []string{"DEMO-1"}) || !slices.Equal(done, []string{"DEMO-1"}) || !slices.Equal(all, []string{"DEMO-2", "DEMO-1"}) {
		t.Fatalf("lists after the close: open %v, closed %v, done %v, all %v", open, closed, done, all)
	}
	evs := e.events(api.EvIssueUpdated)
	if len(evs) != 1 || evs[0].Actor != api.VCSActor || evs[0].Data["pr"] != float64(7) || evs[0].Data["key"] != "DEMO-1" {
		t.Fatalf("events: %+v", evs)
	}
	if b, _ := json.Marshal(e.events()); strings.Contains(string(b), "secret") || strings.Contains(string(b), "Fixes") {
		t.Fatalf("events carry text: %s", b)
	}

	// A pull request the store has unchanged is not read again: an issue filed after it last
	// changed is linked at its next change (updated_at moves with every edit).
	other := api.PullRequest{Number: 8, Title: "feat: b", Body: "Part of DEMO-3", HeadRef: "feat/b", HeadSHA: e.commit(), BaseRef: "main",
		State: api.PROpen, UpdatedAt: e.clock.Now()}
	e.putPRs("", other)
	e.issue(store.IssueInput{Title: "t3"})
	e.putPRs("", other)
	if is3 := get(3); len(is3.Links) != 0 {
		t.Fatalf("an unchanged pull request was read again: %+v", is3.Links)
	}
	e.clock.Advance(time.Minute)
	other.UpdatedAt = e.clock.Now()
	e.putPRs("", other)
	if is3 := get(3); len(is3.Links) != 1 || is3.Links[0].Ref != "pr:8" {
		t.Fatalf("a changed pull request was not read: %+v", is3.Links)
	}
}
