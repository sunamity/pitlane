package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func approvalAt(state string, stale bool) api.Approval {
	a := api.Approval{Project: "app", Subject: "pr:7", PR: 7, Title: "feat: dark mode", State: state, Round: 1, Stale: stale,
		HeadSHA: strings.Repeat("b", 40), Attachments: []api.Attachment{}}
	if api.Decided(state) {
		a.Decision = &api.ApprovalDecision{Decision: state, By: "owner", At: time.Now(), HeadSHA: strings.Repeat("a", 40), Comment: "Raise the contrast"}
	}
	return a
}

// approvals --wait waits while pending and exits by the decision: 0 approved, 3 changes
// requested, 1 approved at an older commit.
func TestApprovalsWait(t *testing.T) {
	for _, c := range []struct {
		final api.Approval
		code  int
	}{
		{approvalAt(api.ApprovalApproved, false), ExitOK},
		{approvalAt(api.ApprovalChangesRequested, false), ExitDeclined},
		{approvalAt(api.ApprovalApproved, true), ExitFailed},
	} {
		f := clienttest.New()
		f.Sequences["approvals.get"] = []any{approvalAt(api.ApprovalPending, false), approvalAt(api.ApprovalPending, false), c.final}
		ta := newTestApp(t, f)
		if code := ta.run("approvals", "--project", "app", "--pr", "7", "--wait"); code != c.code {
			t.Errorf("%s stale=%v: exit %d, want %d: %s %s", c.final.State, c.final.Stale, code, c.code, ta.out.String(), ta.errb.String())
		}
		calls := f.CallsOf("approvals.get")
		if len(calls) != 3 || calls[0].Path["subject"] != "pr:7" || calls[1].Query["wait_ms"][0] != "60000" {
			t.Fatalf("calls: %+v", calls)
		}
		if c.final.State == api.ApprovalChangesRequested && !strings.Contains(ta.out.String(), "Raise the contrast") {
			t.Errorf("the comment is not printed: %s", ta.out.String())
		}
		f.Close()
	}
}

// attach uploads each file and link with its metadata; request-approval sends the summary and
// the agent labels; approve and decline decide; the list prints a table.
func TestApprovalCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["approvals.attach"] = api.Attachment{ID: "at0000000000000001", Kind: api.AttachImage, Round: 1, Size: 10}
	f.Canned["approvals.request"] = approvalAt(api.ApprovalPending, false)
	f.Canned["approvals.decide"] = approvalAt(api.ApprovalApproved, false)
	f.Canned["approvals.list"] = []api.Approval{approvalAt(api.ApprovalPending, false)}
	dir := t.TempDir()
	shot := filepath.Join(dir, "a.png")
	os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\nxx"), 0o644)

	ta := newTestApp(t, f)
	if code := ta.run("attach", "--project", "app", "--branch", "agent/x", "--image", shot, "--variant", "dark", "--role", "after", "--caption", "Queue",
		"--preview-url", "https://preview.example.com"); code != 0 {
		t.Fatalf("attach: %d %s", code, ta.errb.String())
	}
	calls := f.CallsOf("approvals.attach")
	if len(calls) != 2 || calls[0].Path["subject"] != "branch:agent/x" || calls[0].Query["variant"][0] != "dark" || calls[0].Query["role"][0] != "after" ||
		calls[0].Query["kind"][0] != "image" || string(calls[0].Body) != "\x89PNG\r\n\x1a\nxx" || calls[1].Query["url"][0] != "https://preview.example.com" ||
		calls[1].Query["kind"][0] != "preview" || len(calls[1].Body) != 0 {
		t.Fatalf("attach calls: %+v", calls)
	}

	ta = newTestApp(t, f)
	ta.env["PITLANE_AGENT"], ta.env["PITLANE_SESSION"] = "coder", "s1"
	summary := filepath.Join(dir, "summary.md")
	os.WriteFile(summary, []byte("**Dark mode**"), 0o644)
	if code := ta.run("request-approval", "--project", "app", "--pr", "7", "--summary-file", summary); code != 0 {
		t.Fatalf("request: %d %s", code, ta.errb.String())
	}
	var req api.ApprovalRequest
	json.Unmarshal(f.CallsOf("approvals.request")[0].Body, &req)
	if req.Summary != "**Dark mode**" || req.Labels["agent"] != "coder" || req.Labels["session"] != "s1" {
		t.Fatalf("request: %+v", req)
	}

	ta = newTestApp(t, f)
	if code := ta.run("decline", "--project", "app", "--pr", "7"); code != ExitUsage {
		t.Fatalf("decline without a comment: %d", code)
	}
	ta = newTestApp(t, f)
	if code := ta.run("approve", "--project", "app", "--pr", "7", "--comment", "ok"); code != 0 {
		t.Fatalf("approve: %d %s", code, ta.errb.String())
	}
	var d api.DecideRequest
	json.Unmarshal(f.CallsOf("approvals.decide")[0].Body, &d)
	if d.Decision != api.ApprovalApproved || d.Comment != "ok" {
		t.Fatalf("decide: %+v", d)
	}

	ta = newTestApp(t, f)
	if code := ta.run("approvals", "--project", "app"); code != 0 || !strings.Contains(ta.out.String(), "feat: dark mode") {
		t.Fatalf("list: %d %s", code, ta.out.String())
	}
}
