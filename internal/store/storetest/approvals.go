package storetest

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (e *env) vcsProject(label string) {
	e.t.Helper()
	spec := demoSpec()
	spec.VCS = &api.VCSSpec{Provider: api.VCSGitHub, Repo: workRepo, ApprovalLabel: label}
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
}

func (e *env) attach(subject, kind, variant, by string, size int64) api.Attachment {
	e.t.Helper()
	a, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: subject, Kind: kind, Variant: variant,
		ContentType: "image/png", Size: size, File: "f-" + e.commit()[32:], UploadedBy: by}, store.AttachLimits{}, "")
	e.must(err)
	return a
}

func (e *env) approval(subject string) api.Approval {
	e.t.Helper()
	a, err := e.s.Approval(e.ctx, org, "demo", subject)
	e.must(err)
	return a
}

// decide decides subject's pending request as actor, naming the request and head it sees.
func (e *env) decide(subject, decision, comment, actor string) (api.Approval, error) {
	e.t.Helper()
	a := e.approval(subject)
	return e.s.DecideApproval(e.ctx, org, "demo", subject, api.DecideRequest{Decision: decision, Comment: comment, Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}, store.AttachLimits{}, actor)
}

func (e *env) putPRs(label string, prs ...api.PullRequest) {
	e.t.Helper()
	e.must(e.s.PutWork(e.ctx, org, "demo", workRepo, store.WorkUpdate{PRs: prs, ApprovalLabel: label}))
}

// testApprovals: evidence is attached in rounds (draft until requested), a request replaces the
// pending one, a decision names the request it saw and records the head commit, new commits make
// it stale, a later attachment opens the next round, history keeps every step, and events carry
// no text.
func testApprovals(t *testing.T, e *env) {
	e.vcsProject("")
	head1, head2 := e.commit(), e.commit()
	e.putPRs("", api.PullRequest{Number: 7, Title: "feat: dark mode", HeadRef: "feat/dark", HeadSHA: head1, BaseRef: "main", State: api.PROpen,
		URL: "https://github.com/example-org/app/pull/7"})

	if _, err := e.s.Approval(e.ctx, org, "demo", "pr:7"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("no approval yet: %v", err)
	}
	sched := e.s.SchedChanges()
	light := e.attach("pr:7", api.AttachImage, api.VariantLight, "agent-tok", 100)
	select {
	case <-sched:
		t.Fatal("an attachment woke lease polls")
	default:
	}
	a := e.approval("pr:7")
	if a.State != api.ApprovalDraft || a.Round != 1 || len(a.Attachments) != 1 || a.Attachments[0].ID != light.ID || a.PR != 7 ||
		a.Title != "feat: dark mode" || a.Branch != "feat/dark" || a.HeadSHA != head1 || a.URL == "" || a.Notice == "" {
		t.Fatalf("draft: %+v", a)
	}
	// Every upload is kept, also one with the same kind, variant, role and caption.
	again := e.attach("pr:7", api.AttachImage, api.VariantLight, "agent-tok", 120)
	dark := e.attach("pr:7", api.AttachImage, api.VariantDark, "agent-tok", 100)
	_, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:7", Kind: api.AttachPreview, URL: "https://preview.example.com/7", UploadedBy: "agent-tok"}, store.AttachLimits{}, "")
	e.must(err)
	if a = e.approval("pr:7"); len(a.Attachments) != 4 || a.Attachments[0].ID != light.ID || a.Attachments[1].ID != again.ID || a.Attachments[2].ID != dark.ID || a.Attachments[3].URL == "" {
		t.Fatalf("attachments: %+v", a.Attachments)
	}
	for _, bad := range []api.Attachment{
		{Project: "demo", Subject: "pr:7", Kind: api.AttachPreview, URL: "http://preview.example.com"},
		{Project: "demo", Subject: "pr:7", Kind: api.AttachPreview, URL: "https://user:pw@preview.example.com"},
		{Project: "demo", Subject: "pr:7", Kind: api.AttachPreview, Size: 10, ContentType: "image/png"},
		{Project: "demo", Subject: "pr:7", Kind: "html", Size: 10},
		{Project: "demo", Subject: "pr:x", Kind: api.AttachImage, Size: 10},
		{Project: "demo", Subject: "pr:7", Kind: api.AttachImage, Variant: "sepia", Size: 10},
	} {
		if _, err := e.s.Attach(e.ctx, org, bad, store.AttachLimits{}, ""); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "nope", Subject: "pr:7", Kind: api.AttachImage, Size: 1}, store.AttachLimits{}, ""); !api.IsCode(err, api.CodeUnknownProject) {
		t.Errorf("unknown project: %v", err)
	}

	// Requests: the second replaces the first.
	agent := &api.WorkAgent{Agent: "coder", Session: "s1"}
	a, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:7", Summary: "first", Actor: "agent-tok", Agent: agent})
	e.must(err)
	first := a.Request
	a, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:7", Summary: "**Dark mode** for the queue", Actor: "agent-tok"})
	e.must(err)
	if a.State != api.ApprovalPending || a.Request == first || a.Summary != "**Dark mode** for the queue" || a.RequestedBy != "agent-tok" ||
		a.RequestSHA != head1 || a.Agent == nil || a.Agent.Agent != "coder" || len(a.Attachments) != 4 || a.Stale {
		t.Fatalf("pending: %+v", a)
	}
	if _, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:7", Summary: strings.Repeat("x", api.ApprovalSummaryMax+1)}); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("long summary: %v", err)
	}

	// Decisions: of the request seen, with a comment when changes are requested.
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Request: first, Evidence: a.Evidence, HeadSHA: head1}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a replaced request: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "changes_requested", Comment: "  "}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("changes without a comment: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "maybe"}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("bad decision: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve"}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("no request named: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Request: a.Request, Evidence: a.Evidence, HeadSHA: head2}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("another head than the decider saw: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Request: a.Request, Evidence: a.Evidence, HeadSHA: head1}, store.AttachLimits{}, "AGENT-tok"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("the requester approves its own request: %v", err)
	}
	// Evidence that changes while the request is pending (here one more) counts: a decision on
	// what the decider saw before is refused. The request stays the agent's.
	seen := a.Evidence
	e.attach("pr:7", api.AttachImage, api.VariantDark, "agent-tok", 90)
	if a = e.approval("pr:7"); a.Evidence != seen+1 || a.State != api.ApprovalPending || len(a.History) != 2 || a.RequestedBy != "agent-tok" {
		t.Fatalf("evidence changed: %+v", a)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Request: a.Request, Evidence: seen, HeadSHA: head1}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a decision on changed evidence: %v", err)
	}
	a, err = e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Comment: "Looks right", Request: a.Request, Evidence: a.Evidence, HeadSHA: head1}, store.AttachLimits{}, "owner")
	e.must(err)
	if a.State != api.ApprovalApproved || a.Decision == nil || a.Decision.By != "owner" || a.Decision.HeadSHA != head1 || a.Decision.Comment != "Looks right" ||
		len(a.History) != 3 || a.History[2].Kind != api.EntryDecided || a.Stale {
		t.Fatalf("approved: %+v", a)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:7", api.DecideRequest{Decision: "approve", Request: a.Request, Evidence: a.Evidence, HeadSHA: head1}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	evs := e.events(api.EvApprovalRequested, api.EvApprovalDecided, api.EvAttachmentAdded)
	if len(evs) != 8 || evs[7].Type != api.EvApprovalDecided || evs[7].Data["decision"] != api.ApprovalApproved || evs[7].Actor != "owner" {
		t.Fatalf("events: %+v", evs)
	}
	for _, ev := range evs {
		for k, v := range ev.Data {
			if s, ok := v.(string); ok && (strings.Contains(s, "Dark") || strings.Contains(s, "Looks") || strings.Contains(s, "feat")) {
				t.Errorf("event %s carries text in %s: %q", ev.Type, k, s)
			}
		}
	}

	// A new commit: stale, at the head it was approved at.
	e.putPRs("", api.PullRequest{Number: 7, Title: "feat: dark mode", HeadRef: "feat/dark", HeadSHA: head2, BaseRef: "main", State: api.PROpen})
	if a = e.approval("pr:7"); !a.Stale || a.HeadSHA != head2 || a.Decision.HeadSHA != head1 || a.State != api.ApprovalApproved {
		t.Fatalf("stale: %+v", a)
	}

	// The next round: an attachment after the decision opens it; earlier evidence moves to Earlier.
	next := e.attach("pr:7", api.AttachImage, api.VariantLight, "agent-tok", 100)
	a = e.approval("pr:7")
	if a.State != api.ApprovalDraft || a.Round != 2 || a.Decision != nil || len(a.Attachments) != 1 || a.Attachments[0].ID != next.ID || len(a.Earlier) != 5 {
		t.Fatalf("round 2: %+v", a)
	}
	a, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:7", Summary: "again", Actor: "agent-tok"})
	e.must(err)
	if a.RequestSHA != head2 || a.Stale {
		t.Fatalf("round 2 request: %+v", a)
	}
	a, err = e.decide("pr:7", "changes_requested", "The contrast is too low", "owner")
	e.must(err)
	if a.State != api.ApprovalChangesRequested || a.Round != 2 || len(a.History) != 5 {
		t.Fatalf("changes requested: %+v", a)
	}
	if ps, err := e.s.Participants(e.ctx, org, "demo", "pr:7"); err != nil || len(ps) != 1 || ps[0] != "agent-tok" {
		t.Fatalf("participants: %v %v", ps, err)
	}

	// Lists by state.
	list := func(states ...string) []api.Approval {
		as, err := e.s.Approvals(e.ctx, org, store.ApprovalFilter{States: states})
		e.must(err)
		return as
	}
	if n := len(list(api.ApprovalPending)); n != 0 {
		t.Fatalf("pending: %d", n)
	}
	if as := list(api.ApprovalApproved, api.ApprovalChangesRequested); len(as) != 1 || as[0].History != nil || len(as[0].Attachments) != 1 {
		t.Fatalf("decided: %+v", as)
	}

	// Below vcs.expose, a list shows the visible projects' approvals and the participant's own.
	for _, c := range []struct {
		who     string
		visible []string
		want    int
	}{{"AGENT-TOK", nil, 1}, {"stranger", nil, 0}, {"stranger", []string{"demo"}, 1}} {
		as, err := e.s.Approvals(e.ctx, org, store.ApprovalFilter{Participant: c.who, Visible: c.visible})
		e.must(err)
		if len(as) != c.want {
			t.Errorf("participant %s, visible %v: %d approvals, want %d", c.who, c.visible, len(as), c.want)
		}
	}

	// Deleting an attachment: openOnly (a submit caller) only from a round not yet decided.
	if _, err := e.s.DeleteAttachment(e.ctx, org, next.ID, "agent-tok", true); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("from a decided round: %v", err)
	}
	if _, err := e.s.DeleteAttachment(e.ctx, org, next.ID, "owner", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AttachmentByID(e.ctx, org, next.ID); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("deleted: %v", err)
	}
	third := e.attach("pr:7", api.AttachImage, "", "agent-tok", 10) // opens round 3
	keep := e.attach("pr:7", api.AttachImage, "", "agent-tok", 10)
	before := e.approval("pr:7").Evidence
	if _, err := e.s.DeleteAttachment(e.ctx, org, third.ID, "agent-tok", true); err != nil {
		t.Fatal(err)
	}
	if a = e.approval("pr:7"); a.Round != 3 || len(a.Attachments) != 1 || a.Attachments[0].ID != keep.ID || a.Evidence != before+1 {
		t.Fatalf("after deleting from the open round: %+v", a)
	}
	if evs := e.events(api.EvAttachmentDeleted); len(evs) != 2 || evs[1].Actor != "agent-tok" || evs[1].Data["attachment"] != third.ID ||
		evs[1].Data["uploaded_by"] != "agent-tok" || evs[0].Actor != "owner" {
		t.Fatalf("deletion events: %+v", evs)
	}
}

// testApprovalBranch: an agent's branch without a pull request: its head is the newest job's
// commit on it, and once a pull request is opened for the branch the approval shows it.
func testApprovalBranch(t *testing.T, e *env) {
	e.vcsProject("")
	j := e.submit("unit", onBranch("agent/fix", ""))
	a, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "branch:agent/fix", Summary: "s", Title: "Fix the empty state", Actor: "agent-tok"})
	e.must(err)
	if a.Branch != "agent/fix" || a.PR != 0 || a.RequestSHA != j.Commit || a.HeadSHA != j.Commit || a.Title != "Fix the empty state" {
		t.Fatalf("branch: %+v", a)
	}
	later := e.submit("unit", onBranch("agent/fix", ""))
	if a = e.approval("branch:agent/fix"); !a.Stale || a.HeadSHA != later.Commit {
		t.Fatalf("a new job on the branch: %+v", a)
	}
	e.putPRs("", api.PullRequest{Number: 12, Title: "fix: empty state", HeadRef: "agent/fix", HeadSHA: later.Commit, BaseRef: "main", State: api.PROpen})
	if a = e.approval("branch:agent/fix"); a.PR != 12 || a.Title != "fix: empty state" || !a.Stale || a.HeadSHA != later.Commit {
		t.Fatalf("with a pull request: %+v", a)
	}
	// A caller below vcs.expose writes only to what it alone takes part in (checked in the
	// transaction; names compare without case).
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "branch:agent/fix", Kind: api.AttachPreview, URL: "https://p.example.com",
		UploadedBy: "stranger"}, store.AttachLimits{}, "stranger"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("a stranger joins: %v", err)
	}
	if _, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "branch:agent/fix", Summary: "x", Actor: "stranger", Only: "stranger"}); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("a stranger requests: %v", err)
	}
	if _, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "branch:agent/fix", Summary: "again", Actor: "AGENT-TOK", Only: "AGENT-TOK"}); err != nil {
		t.Fatalf("the requester again: %v", err)
	}
	if _, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "branch:a..b", Summary: "s"}); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("bad branch: %v", err)
	}
}

// testApprovalLabel: a pull request that newly carries vcs.approval_label gets a request (once,
// not at every sync, never over a pending one); removing and adding the label asks again.
func testApprovalLabel(t *testing.T, e *env) {
	const label = "needs-owner-ui"
	e.vcsProject(label)
	head := e.commit()
	pr := api.PullRequest{Number: 9, Title: "feat: new settings page", HeadRef: "feat/settings", HeadSHA: head, BaseRef: "main", State: api.PROpen, Labels: []string{"ui", label}}
	e.putPRs(label, pr)
	a := e.approval("pr:9")
	if a.State != api.ApprovalPending || a.Summary != "feat: new settings page" || len(a.History) != 1 || a.History[0].Source != "label" || a.RequestSHA != head {
		t.Fatalf("labelled: %+v", a)
	}
	e.putPRs(label, pr) // the next sync: no new request
	if a = e.approval("pr:9"); len(a.History) != 1 {
		t.Fatalf("a second sync asked again: %+v", a.History)
	}
	_, err := e.decide("pr:9", "approve", "", "owner")
	e.must(err)
	e.putPRs(label, pr) // still labelled after the decision: no new request
	if a = e.approval("pr:9"); a.State != api.ApprovalApproved || len(a.History) != 2 {
		t.Fatalf("decided, still labelled: %+v", a)
	}
	pr.Labels = []string{"ui"}
	e.putPRs(label, pr)
	pr.Labels = []string{"ui", label}
	e.putPRs(label, pr)
	if a = e.approval("pr:9"); a.State != api.ApprovalPending || a.Round != 2 || len(a.History) != 3 {
		t.Fatalf("labelled again: %+v", a)
	}
	// An agent's pending request is never replaced by the label.
	pr2 := api.PullRequest{Number: 10, Title: "feat: b", HeadRef: "feat/b", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen}
	e.putPRs(label, pr2)
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:10", Summary: "the agent's summary", Actor: "agent-tok"})
	e.must(err)
	pr2.Labels = []string{label}
	e.putPRs(label, pr2)
	if a = e.approval("pr:10"); a.Summary != "the agent's summary" || len(a.History) != 1 {
		t.Fatalf("label over a pending request: %+v", a)
	}
	// A closed pull request is never asked about.
	e.putPRs(label, api.PullRequest{Number: 11, Title: "c", HeadRef: "c", HeadSHA: e.commit(), BaseRef: "main", State: api.PRClosed, Labels: []string{label}})
	if _, err := e.s.Approval(e.ctx, org, "demo", "pr:11"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("closed: %v", err)
	}
}

// testApprovalLimits: attachments count against a project's and the server's caps, checked
// when the row is stored; every kept attachment counts.
func testApprovalLimits(t *testing.T, e *env) {
	e.vcsProject("")
	lim := store.AttachLimits{Project: 1000, Total: 1500}
	add := func(subject, variant string, size int64) error {
		_, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: subject, Kind: api.AttachImage, Variant: variant, Size: size, File: "f" + e.commit()[30:]}, lim, "")
		return err
	}
	e.must(add("pr:1", "light", 600))
	e.must(add("pr:1", "light", 300)) // kept beside the 600
	if err := add("pr:1", "dark", 200); !api.IsCode(err, api.CodeTooLarge) {
		t.Fatalf("over the project cap: %v", err)
	}
	other := demoSpec()
	other.Project = "other"
	_, err := e.s.ApplyProject(e.ctx, org, other, false, "admin")
	e.must(err)
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "other", Subject: "pr:1", Kind: api.AttachImage, Size: 700, File: "g"}, lim, ""); !api.IsCode(err, api.CodeTooLarge) {
		t.Fatalf("over the total cap: %v", err)
	}
	// Links take no space.
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:1", Kind: api.AttachPreview, URL: "https://p.example.com"}, lim, ""); err != nil {
		t.Fatal(err)
	}
	files, err := e.s.AttachmentFiles(e.ctx, org)
	e.must(err)
	if len(files["demo"]) != 2 {
		t.Fatalf("files: %v", files)
	}
}

// testApprovalRetention: approvals decided before the cutoff go with their history and
// attachments (the stored files are returned), so do those of pull requests closed before it
// and stale drafts; pending ones of open pull requests stay.
func testApprovalRetention(t *testing.T, e *env) {
	e.vcsProject("")
	open := api.PullRequest{Number: 1, Title: "a", HeadRef: "a", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen}
	closing := api.PullRequest{Number: 2, Title: "b", HeadRef: "b", HeadSHA: e.commit(), BaseRef: "main", State: api.PROpen}
	e.putPRs("", open, closing)
	for _, sub := range []string{"pr:1", "pr:2", "pr:3", "branch:agent/x"} {
		e.attach(sub, api.AttachImage, "", "agent-tok", 10)
	}
	for _, sub := range []string{"pr:1", "pr:2", "pr:3"} {
		_, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: sub, Summary: "s", Actor: "agent-tok"})
		e.must(err)
	}
	_, err := e.decide("pr:3", "approve", "", "owner")
	e.must(err)
	closed := e.clock.Now()
	closing.State, closing.ClosedAt = api.PRClosed, &closed
	e.putPRs("", closing)

	e.clock.Advance(time.Hour)
	if files, n, err := e.s.PurgeApprovals(e.ctx, org, e.clock.Now().Add(-2*time.Hour)); err != nil || n != 0 || len(files) != 0 {
		t.Fatalf("nothing is old enough: %d %v %v", n, files, err)
	}
	files, n, err := e.s.PurgeApprovals(e.ctx, org, e.clock.Now())
	e.must(err)
	if n != 3 || len(files) != 3 {
		t.Fatalf("purged %d approvals, %d files", n, len(files))
	}
	if _, err := e.s.Approval(e.ctx, org, "demo", "pr:1"); err != nil {
		t.Fatalf("a pending approval of an open pull request went: %v", err)
	}
	for _, sub := range []string{"pr:2", "pr:3", "branch:agent/x"} {
		if _, err := e.s.Approval(e.ctx, org, "demo", sub); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%s stayed: %v", sub, err)
		}
	}
}

// testApprovalMarks: a decision carries marks on the round's screenshots, numbered in order,
// each naming its screenshot, and the marked copies the caller rendered; marks are checked
// (shape, coordinates, text, count) and must name an image file of the round decided. The
// history keeps them, the next round shows them as the previous decision's, deleting the
// screenshot deletes its marked copies, and retention returns their files.
func testApprovalMarks(t *testing.T, e *env) {
	e.vcsProject("")
	head := e.commit()
	e.putPRs("", api.PullRequest{Number: 9, Title: "feat: inbox", HeadRef: "feat/inbox", HeadSHA: head, BaseRef: "main", State: api.PROpen})
	old, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:9", Kind: api.AttachImage, ContentType: "image/png", Size: 10,
		File: "f-old.png", UploadedBy: "agent-tok", Caption: "Inbox"}, store.AttachLimits{}, "")
	e.must(err)
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:9", Summary: "s", HeadSHA: head, Actor: "agent-tok"})
	e.must(err)
	_, err = e.decide("pr:9", "approve", "", "owner")
	e.must(err)
	// Round 2: a dark screenshot, a video and a link.
	shot, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:9", Kind: api.AttachImage, Variant: "dark", Role: "after",
		ContentType: "image/png", Size: 10, File: "f-shot.png", UploadedBy: "agent-tok", Caption: "Inbox"}, store.AttachLimits{}, "")
	e.must(err)
	video := e.attach("pr:9", api.AttachVideo, "", "agent-tok", 10)
	link, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:9", Kind: api.AttachImage, URL: "https://img.example.com/x.png", UploadedBy: "agent-tok"}, store.AttachLimits{}, "")
	e.must(err)
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:9", Summary: "s2", HeadSHA: head, Actor: "agent-tok"})
	e.must(err)
	a := e.approval("pr:9")
	decide := func(decision, comment string, marks []api.ApprovalMark, marked []api.MarkedImage) (api.Approval, error) {
		return e.s.DecideApproval(e.ctx, org, "demo", "pr:9", api.DecideRequest{Decision: decision, Comment: comment, Request: a.Request, Evidence: a.Evidence,
			HeadSHA: a.HeadSHA, Marks: marks, Marked: marked}, store.AttachLimits{}, "owner")
	}
	box := func(att string, text string) api.ApprovalMark {
		return api.ApprovalMark{Attachment: att, X: 0.1, Y: 0.2, W: 0.3, H: 0.4, Text: text}
	}
	for name, marks := range map[string][]api.ApprovalMark{
		"a screenshot of the earlier round": {box(old.ID, "x")},
		"a video":                           {box(video.ID, "x")},
		"a link":                            {box(link.ID, "x")},
		"no such attachment":                {box("at0000000000000000", "x")},
		"no attachment":                     {box("", "x")},
		"off the screenshot":                {{Attachment: shot.ID, X: 0.8, Y: 0.2, W: 0.3, H: 0.1}},
		"negative":                          {{Attachment: shot.ID, X: -0.1, Y: 0.2, W: 0.3, H: 0.1}},
		"no size":                           {{Attachment: shot.ID, X: 0.1, Y: 0.2, W: 0, H: 0.1}},
		"an arrow of one point":             {{Attachment: shot.ID, Shape: api.MarkArrow, Points: [][2]float64{{0.1, 0.1}}}},
		"an arrow off it":                   {{Attachment: shot.ID, Shape: api.MarkArrow, Points: [][2]float64{{0.1, 0.1}, {1.2, 0.5}}}},
		"a circle":                          {{Attachment: shot.ID, Shape: "circle", X: 0.1, Y: 0.1, W: 0.1, H: 0.1}},
		"too long a text":                   {box(shot.ID, strings.Repeat("x", api.MarkTextMax+1))},
		"text not UTF-8":                    {box(shot.ID, "\xff")},
		"too many": func() []api.ApprovalMark {
			var ms []api.ApprovalMark
			for range api.MaxMarks + 1 {
				ms = append(ms, box(shot.ID, "x"))
			}
			return ms
		}(),
	} {
		if _, err := decide("changes_requested", "c", marks, nil); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Changes requested need a comment or a mark's text.
	if _, err := decide("changes_requested", "", []api.ApprovalMark{box(shot.ID, " ")}, nil); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("no comment, no mark text: %v", err)
	}
	if e.approval("pr:9").State != api.ApprovalPending {
		t.Fatal("a refused decision decided")
	}

	marks := []api.ApprovalMark{
		{N: 7, Attachment: shot.ID, X: 0.1, Y: 0.2, W: 0.3, H: 0.1, Text: "The review link hangs there", Screenshot: "spoofed"},
		{Attachment: shot.ID, Shape: api.MarkArrow, Points: [][2]float64{{0.9, 0.9}, {0.6, 0.5}}, Text: "this box is a mess"},
	}
	marked := []api.MarkedImage{{Attachment: shot.ID, File: "m-shot.png", Size: 99}, {Attachment: video.ID, File: "m-unmarked.png"}}
	got, err := decide("changes_requested", "", marks, marked)
	e.must(err)
	d := got.Decision
	if d == nil || d.Decision != api.ApprovalChangesRequested || len(d.Marks) != 2 {
		t.Fatalf("decision: %+v", d)
	}
	want := `"Inbox" (after, dark)`
	m1, m2 := d.Marks[0], d.Marks[1]
	if m1.N != 1 || m2.N != 2 || m1.Screenshot != want || m2.Screenshot != want || m1.Shape != api.MarkRect || m1.Text != "The review link hangs there" {
		t.Fatalf("marks numbered in order, naming their screenshot: %+v", d.Marks)
	}
	if m2.X != 0.6 || m2.Y != 0.5 || m2.W < 0.2999 || m2.W > 0.3001 || m2.H < 0.3999 || m2.H > 0.4001 {
		t.Fatalf("an arrow's box: %+v", m2)
	}
	seq := got.History[len(got.History)-1].Seq
	if len(d.Marked) != 1 || d.Marked[0].Attachment != shot.ID || d.Marked[0].Path != api.MarkedPath(shot.ID, seq) || d.Marked[0].Size != 99 ||
		len(d.Marked[0].Marks) != 2 || d.Marked[0].Screenshot != want {
		t.Fatalf("marked (only of screenshots marked): %+v", d.Marked)
	}
	// The list shows them too, and the history keeps them.
	list, err := e.s.Approvals(e.ctx, org, store.ApprovalFilter{Project: "demo", States: []string{api.ApprovalChangesRequested}})
	e.must(err)
	if len(list) != 1 || list[0].Decision == nil || len(list[0].Decision.Marks) != 2 || len(list[0].Decision.Marked) != 1 {
		t.Fatalf("list: %+v", list)
	}
	ms, err := e.s.MarkedImages(e.ctx, org, shot.ID)
	e.must(err)
	if len(ms) != 1 || ms[0].File != "m-shot.png" {
		t.Fatalf("marked images: %+v", ms)
	}
	files, err := e.s.AttachmentFiles(e.ctx, org)
	e.must(err)
	if !files["demo"]["m-shot.png"] || files["demo"]["m-unmarked.png"] {
		t.Fatalf("files: %v", files)
	}
	// The next round: the earlier decision's marks stay in the history, with the screenshot.
	e.attach("pr:9", api.AttachImage, "", "agent-tok", 10)
	a = e.approval("pr:9")
	if a.Round != 3 || a.Decision != nil {
		t.Fatalf("round 3: %+v", a)
	}
	prev := a.History[len(a.History)-1]
	if prev.Kind != api.EntryDecided || prev.Round != 2 || len(prev.Marks) != 2 || len(prev.Marked) != 1 {
		t.Fatalf("the previous decision: %+v", prev)
	}
	if !slices.ContainsFunc(a.Earlier, func(x api.Attachment) bool { return x.ID == shot.ID }) {
		t.Fatal("the marked screenshot is among the earlier attachments")
	}
	// Approving with marks: notes.
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:9", Summary: "s3", HeadSHA: head, Actor: "agent-tok"})
	e.must(err)
	a = e.approval("pr:9")
	third := a.Attachments[0]
	got, err = decide("approve", "", []api.ApprovalMark{box(third.ID, "nit: spacing")}, nil)
	e.must(err)
	if got.State != api.ApprovalApproved || len(got.Decision.Marks) != 1 || len(got.Decision.Marked) != 0 {
		t.Fatalf("approved with a note: %+v", got.Decision)
	}
	// Deleting the screenshot deletes its marked copies.
	_, err = e.s.DeleteAttachment(e.ctx, org, shot.ID, "owner", false)
	e.must(err)
	if ms, _ := e.s.MarkedImages(e.ctx, org, shot.ID); len(ms) != 0 {
		t.Fatalf("marked copies stayed: %+v", ms)
	}
	// Retention returns the marked copies' files.
	e.attach("pr:9", api.AttachImage, "", "agent-tok", 10)
	_, err = e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:9", Summary: "s4", HeadSHA: head, Actor: "agent-tok"})
	e.must(err)
	a = e.approval("pr:9")
	_, err = decide("changes_requested", "", []api.ApprovalMark{box(a.Attachments[0].ID, "again")}, []api.MarkedImage{{Attachment: a.Attachments[0].ID, File: "m-4.png", Size: 5}})
	e.must(err)
	e.clock.Advance(time.Hour)
	purged, _, err := e.s.PurgeApprovals(e.ctx, org, e.clock.Now())
	e.must(err)
	if !slices.ContainsFunc(purged, func(x api.Attachment) bool { return x.File == "m-4.png" && x.Project == "demo" }) {
		t.Fatalf("purged files: %+v", purged)
	}
}

// testApprovalMarkedLimits: marked screenshots count against the attachment caps like uploads.
// A decision keeps the marked screenshots that fit (in order) and names no file of the others; its
// marks go with it all the same. CheckDecide refuses what DecideApproval would, recording nothing.
func testApprovalMarkedLimits(t *testing.T, e *env) {
	e.vcsProject("")
	head := e.commit()
	e.putPRs("", api.PullRequest{Number: 9, Title: "feat: inbox", HeadRef: "feat/inbox", HeadSHA: head, BaseRef: "main", State: api.PROpen})
	one := e.attach("pr:9", api.AttachImage, "light", "agent-tok", 400)
	two := e.attach("pr:9", api.AttachImage, "dark", "agent-tok", 400)
	_, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:9", Summary: "s", HeadSHA: head, Actor: "agent-tok"})
	e.must(err)
	a := e.approval("pr:9")
	d := api.DecideRequest{Decision: "changes_requested", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA,
		Marks: []api.ApprovalMark{
			{Attachment: one.ID, X: 0.1, Y: 0.1, W: 0.2, H: 0.2, Text: "here"},
			{Attachment: two.ID, X: 0.1, Y: 0.1, W: 0.2, H: 0.2, Text: "and here"},
		},
		Marked: []api.MarkedImage{{Attachment: one.ID, File: "m-one.png", Size: 150}, {Attachment: two.ID, File: "m-two.png", Size: 150}},
	}

	// Checked, nothing recorded: as the decision would be; refused as it would be.
	e.must(e.s.CheckDecide(e.ctx, org, "demo", "pr:9", d, "owner"))
	if e.approval("pr:9").State != api.ApprovalPending {
		t.Fatal("CheckDecide decided")
	}
	stale := d
	stale.HeadSHA = e.commit()
	if err := e.s.CheckDecide(e.ctx, org, "demo", "pr:9", stale, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("an old head: %v", err)
	}
	stale = d
	stale.Evidence++
	if err := e.s.CheckDecide(e.ctx, org, "demo", "pr:9", stale, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("other evidence: %v", err)
	}
	if err := e.s.CheckDecide(e.ctx, org, "demo", "pr:9", d, "agent-tok"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("its requester: %v", err)
	}
	wrong := d
	wrong.Marks = []api.ApprovalMark{{Attachment: "at0000000000000000", X: 0.1, Y: 0.1, W: 0.2, H: 0.2}}
	if err := e.s.CheckDecide(e.ctx, org, "demo", "pr:9", wrong, "owner"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("a mark on no screenshot: %v", err)
	}

	// 800 stored: the first marked screenshot fits under 1000, the second does not.
	decided, err := e.s.DecideApproval(e.ctx, org, "demo", "pr:9", d, store.AttachLimits{Project: 1000, Total: 5000}, "owner")
	e.must(err)
	if ms := decided.Decision.Marked; len(ms) != 1 || ms[0].Attachment != one.ID || len(decided.Decision.Marks) != 2 {
		t.Fatalf("marked within the caps: %+v", decided.Decision)
	}
	files, err := e.s.AttachmentFiles(e.ctx, org)
	e.must(err)
	if files["demo"]["m-two.png"] || !files["demo"]["m-one.png"] {
		t.Fatalf("files: %+v", files)
	}
	// The marked screenshot kept counts: 950 stored, so 100 more do not fit; 50 do.
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:9", Kind: api.AttachImage, Size: 100, File: "f-more"},
		store.AttachLimits{Project: 1000}, ""); !api.IsCode(err, api.CodeTooLarge) {
		t.Fatalf("over the cap with the marked screenshot: %v", err)
	}
	if _, err := e.s.Attach(e.ctx, org, api.Attachment{Project: "demo", Subject: "pr:9", Kind: api.AttachImage, Size: 50, File: "f-less"},
		store.AttachLimits{Project: 1000}, ""); err != nil {
		t.Fatal(err)
	}
}

func testApprovalWithdrawal(t *testing.T, e *env) {
	e.vcsProject("")
	const sub = "pr:7"
	shot := e.attach(sub, api.AttachImage, "", "first", 10)
	request := func(by string) api.Approval {
		a, err := e.s.RequestApproval(e.ctx, org, store.ApprovalInput{Project: "demo", Subject: sub, Summary: "Summary", Actor: by})
		e.must(err)
		return a
	}
	withdraw := func(by string, admin bool, req api.WithdrawRequest) (api.Approval, error) {
		return e.s.WithdrawApproval(e.ctx, org, "demo", sub, req, by, admin)
	}
	first := request("first")
	current := request("second")
	if _, err := withdraw("first", false, api.WithdrawRequest{}); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("earlier requester: %v", err)
	}
	if _, err := withdraw("owner", true, api.WithdrawRequest{Request: first.Request}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("replaced request: %v", err)
	}
	if _, err := withdraw("second", false, api.WithdrawRequest{Reason: strings.Repeat("x", api.ApprovalCommentMax+1)}); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("long reason: %v", err)
	}
	e.clock.Advance(time.Minute)
	draft, err := withdraw("second", false, api.WithdrawRequest{Request: current.Request, Reason: "Too early"})
	e.must(err)
	if draft.State != api.ApprovalDraft || draft.Request != 0 || draft.RequestedBy != "" || draft.Summary != "" || draft.Decision != nil ||
		draft.Round != current.Round || draft.Evidence != current.Evidence || len(draft.Attachments) != 1 || draft.Attachments[0].ID != shot.ID || len(draft.History) != 3 {
		t.Fatalf("draft: %+v", draft)
	}
	if entry := draft.History[2]; entry.Kind != api.EntryWithdrawn || entry.By != "second" || !entry.At.Equal(e.clock.Now()) ||
		entry.Reason != "Too early" || entry.Round != current.Round || !draft.UpdatedAt.Equal(entry.At) {
		t.Fatalf("withdrawal: %+v", entry)
	}
	if _, err := withdraw("owner", true, api.WithdrawRequest{}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("draft: %v", err)
	}
	if _, err := e.s.DecideApproval(e.ctx, org, "demo", sub, api.DecideRequest{Decision: "approve", Request: current.Request, Evidence: current.Evidence}, store.AttachLimits{}, "owner"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("withdrawn request: %v", err)
	}
	next := request("second")
	if next.Round != current.Round || next.Request != 4 || len(next.Attachments) != 1 || next.Attachments[0].ID != shot.ID {
		t.Fatalf("requested again: %+v", next)
	}
	_, err = e.decide(sub, "approve", "", "owner")
	e.must(err)
	if _, err := withdraw("owner", true, api.WithdrawRequest{}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("decided: %v", err)
	}
	if evs := e.events(api.EvApprovalWithdrawn); len(evs) != 1 || evs[0].Actor != "second" || evs[0].Data["approval"] != draft.ID || evs[0].Data["reason"] != nil {
		t.Fatalf("withdrawal events: %+v", evs)
	}
}

func testApprovalSyncWithdrawal(t *testing.T, e *env) {
	e.vcsProject("")
	for i, state := range []string{api.PRClosed, api.PRMerged} {
		pr := api.PullRequest{Number: i + 1, State: api.PROpen, HeadSHA: e.commit(), HeadRef: "topic", BaseRef: "main"}
		e.putPRs("", pr)
		sub := api.PRSubject(pr.Number)
		in := store.ApprovalInput{Project: "demo", Subject: sub, Summary: "review", Actor: "agent"}
		_, err := e.s.RequestApproval(e.ctx, org, in)
		e.must(err)
		closed := e.clock.Now()
		pr.State, pr.ClosedAt = state, &closed
		e.putPRs("", pr)
		e.putPRs("", pr)
		a := e.approval(sub)
		reason := "pull request closed"
		if state == api.PRMerged {
			reason = "merged"
		}
		if a.State != api.ApprovalDraft || a.PRState != state || a.Request != 0 || a.Decision != nil || len(a.History) != 2 ||
			a.History[1].Kind != api.EntryWithdrawn || a.History[1].By != "vcs:sync" || a.History[1].Reason != reason {
			t.Fatalf("%s: %+v", state, a)
		}
		if _, err := e.s.RequestApproval(e.ctx, org, in); !api.IsCode(err, api.CodeConflict) {
			t.Fatalf("request on %s: %v", state, err)
		}
	}
	if evs := e.events(api.EvApprovalWithdrawn, api.EvApprovalDecided); len(evs) != 2 || evs[0].Type != api.EvApprovalWithdrawn || evs[1].Type != api.EvApprovalWithdrawn {
		t.Fatalf("sync events: %+v", evs)
	}
}
