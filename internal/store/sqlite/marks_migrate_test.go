package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// approvalEntriesV07 is approval_entries as releases before marks created it.
const approvalEntriesV07 = `
CREATE TABLE approval_entries (
	org TEXT NOT NULL, project TEXT NOT NULL, subject TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL,
	round INTEGER NOT NULL, at INTEGER NOT NULL, by TEXT NOT NULL, by_fold TEXT NOT NULL, head_sha TEXT NOT NULL, summary TEXT NOT NULL,
	decision TEXT NOT NULL, comment TEXT NOT NULL, source TEXT NOT NULL, PRIMARY KEY (org, project, subject, seq));
CREATE INDEX approval_entries_by ON approval_entries (org, by_fold) WHERE kind = 'requested';
`

// A database from before marks (no approval_entries.marks, no approval_marked) opens with them:
// its decisions read as before, without marks, and the next decision records marks.
func TestOpenMigratesApprovalMarks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.ApplyProject(ctx, "default", api.ProjectSpec{Project: "web-app", Image: "registry.example.com/web:1", Scopes: map[string]api.ScopeSpec{"test": {Command: "make test", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}, false, "admin"); err != nil {
		t.Fatal(err)
	}
	attach := func() api.Attachment {
		t.Helper()
		a, err := s.Attach(ctx, "default", api.Attachment{Project: "web-app", Subject: "branch:agent/inbox", Kind: api.AttachImage, ContentType: "image/png",
			Size: 10, File: newID("f") + ".png", UploadedBy: "agent-tok", Caption: "Inbox"}, store.AttachLimits{}, "")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	decide := func(decision, comment string, marks []api.ApprovalMark) api.Approval {
		t.Helper()
		if _, err := s.RequestApproval(ctx, "default", store.ApprovalInput{Project: "web-app", Subject: "branch:agent/inbox", Summary: "s", Actor: "agent-tok"}); err != nil {
			t.Fatal(err)
		}
		a, err := s.Approval(ctx, "default", "web-app", "branch:agent/inbox")
		if err != nil {
			t.Fatal(err)
		}
		a, err = s.DecideApproval(ctx, "default", "web-app", "branch:agent/inbox", api.DecideRequest{Decision: decision, Comment: comment, Request: a.Request,
			Evidence: a.Evidence, HeadSHA: a.HeadSHA, Marks: marks}, store.AttachLimits{}, "owner")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	// A screenshot (its table is as it was), then the tables as they were, and its history written
	// by the old schema's columns only (as the release before would).
	attach()
	exec(`DROP TABLE approval_marked`)
	exec(`DROP TABLE approval_entries`)
	exec(approvalEntriesV07)
	exec(`INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, by_fold, head_sha, summary, decision, comment, source)
		VALUES ('default', 'web-app', 'branch:agent/inbox', 1, 'requested', 1, 1000, 'agent-tok', 'agent-tok', '', 's', '', '', ''),
		('default', 'web-app', 'branch:agent/inbox', 2, 'decided', 1, 2000, 'owner', 'owner', '', '', 'changes_requested', 'Tidy the inbox', '')`)
	exec(`UPDATE approvals SET state = 'changes_requested', request = 1 WHERE subject = 'branch:agent/inbox'`)
	s.Close()

	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	a, err := s.Approval(ctx, "default", "web-app", "branch:agent/inbox")
	if err != nil {
		t.Fatal(err)
	}
	if a.Decision == nil || a.Decision.Comment != "Tidy the inbox" || len(a.Decision.Marks) != 0 {
		t.Fatalf("the old decision: %+v", a.Decision)
	}
	shot := attach()
	a = decide("changes_requested", "", []api.ApprovalMark{{Attachment: shot.ID, X: 0.1, Y: 0.1, W: 0.2, H: 0.2, Text: "Still a mess"}})
	if a.Round != 2 || a.Decision == nil || len(a.Decision.Marks) != 1 || a.Decision.Marks[0].Screenshot != `"Inbox"` {
		t.Fatalf("a decision with marks after the upgrade: %+v", a.Decision)
	}
	if _, err := s.MarkedImages(ctx, "default", shot.ID); err != nil {
		t.Fatal(err)
	}
}
