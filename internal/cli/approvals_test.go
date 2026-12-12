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
	a := api.Approval{Project: "app", Subject: "pr:7", PR: 7, Title: "feat: dark mode", State: state, Round: 1, Request: 1, Stale: stale,
		HeadSHA: strings.Repeat("b", 40), Attachments: []api.Attachment{},
		History: []api.ApprovalEntry{{Seq: 1, Kind: api.EntryRequested, Round: 1, By: "agent", Summary: "s"}}}
	if api.Decided(state) {
		a.Decision = &api.ApprovalDecision{Decision: state, By: "owner", At: time.Now(), HeadSHA: strings.Repeat("a", 40), Comment: "Raise the contrast"}
		a.History = append(a.History, api.ApprovalEntry{Seq: 2, Kind: api.EntryDecided, Round: 1, By: "owner", Decision: state, Comment: "Raise the contrast"})
	}
	return a
}

// nextRound is a decided first round with the second already open (a draft).
func nextRound(state string) api.Approval {
	a := approvalAt(state, false)
	a.State, a.Round, a.Request, a.Decision = api.ApprovalDraft, 2, 0, nil
	return a
}

// approvals --wait waits while pending and exits by the decision of the round it waits on: 0
// approved, 3 changes requested, 1 approved at an older commit, also when the next round opened
// before it looked.
func TestApprovalsWait(t *testing.T) {
	withdrawn := approvalAt(api.ApprovalDraft, false)
	withdrawn.Request = 0
	withdrawn.History = append(withdrawn.History, api.ApprovalEntry{Seq: 2, Kind: api.EntryWithdrawn, By: "agent", Round: 1})
	for _, c := range []struct {
		final api.Approval
		code  int
	}{
		{approvalAt(api.ApprovalApproved, false), ExitOK},
		{withdrawn, ExitUsage},
		{approvalAt(api.ApprovalChangesRequested, false), ExitDeclined},
		{approvalAt(api.ApprovalApproved, true), ExitFailed},
		{nextRound(api.ApprovalChangesRequested), ExitDeclined},
		{nextRound(api.ApprovalApproved), ExitOK},
	} {
		f := clienttest.New()
		f.Sequences["approvals.get"] = []any{approvalAt(api.ApprovalPending, false), approvalAt(api.ApprovalPending, false), c.final}
		ta := newTestApp(t, f)
		if code := ta.run("approvals", "--project", "app", "--pr", "7", "--wait"); code != c.code {
			t.Errorf("%s stale=%v: exit %d, want %d: %s %s", c.final.State, c.final.Stale, code, c.code, ta.out.String(), ta.errb.String())
		}
		if c.final.State == api.ApprovalDraft && c.final.Round == 1 && !strings.Contains(ta.errb.String(), "withdrawn by agent") {
			t.Errorf("no withdrawal reported: %s", ta.errb.String())
		}
		calls := f.CallsOf("approvals.get")
		if len(calls) != 3 || calls[0].Path["subject"] != "pr:7" || calls[1].Query["wait_ms"][0] != "60000" || calls[1].Query["round"][0] != "1" {
			t.Fatalf("calls: %+v", calls)
		}
		if c.final.State == api.ApprovalChangesRequested && !strings.Contains(ta.out.String(), "Raise the contrast") {
			t.Errorf("the comment is not printed: %s", ta.out.String())
		}
		f.Close()
	}

	// Nothing to wait for: a draft; and an approval deleted while waiting.
	f := clienttest.New()
	defer f.Close()
	f.Canned["approvals.get"] = nextRound(api.ApprovalApproved) // round 2: a draft
	if code := newTestApp(t, f).run("approvals", "--project", "app", "--pr", "7", "--wait"); code != ExitUsage {
		t.Errorf("a draft: exit %d", code)
	}
	g := clienttest.New()
	defer g.Close()
	g.Sequences["approvals.get"] = []any{approvalAt(api.ApprovalPending, false), approvalAt(api.ApprovalPending, false), api.E(api.CodeNotFound, "", "approval gone")}
	ta := newTestApp(t, g)
	if code := ta.run("approvals", "--project", "app", "--pr", "7", "--wait"); code != ExitApprovalGone {
		t.Errorf("deleted while waiting: exit %d", code)
	}
}

// attach uploads each file and link with its metadata; request-approval sends the summary, the
// commit and the agent labels; nothing decides from the command line; the list prints a table
// and where to decide.
func TestApprovalCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["approvals.attach"] = api.Attachment{ID: "at0000000000000001", Kind: api.AttachImage, Round: 1, Size: 10}
	f.Canned["approvals.request"] = approvalAt(api.ApprovalPending, false)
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
	if req.Summary != "**Dark mode**" || req.Labels["agent"] != "coder" || req.Labels["session"] != "s1" || req.HeadSHA != "" {
		t.Fatalf("request: %+v", req)
	}
	sha := strings.Repeat("c", 40)
	if code := newTestApp(t, f).run("request-approval", "--project", "app", "--branch", "agent/x", "--summary", "s", "--head", sha); code != 0 {
		t.Fatal(code)
	}
	if json.Unmarshal(f.CallsOf("approvals.request")[1].Body, &req); req.HeadSHA != sha {
		t.Fatalf("--head: %+v", req)
	}

	f.Canned["attachments.delete"] = api.Attachment{ID: "at0000000000000001", Project: "app", Subject: "pr:7", Kind: api.AttachImage, Round: 1, Size: 10, Caption: "Queue"}
	ta = newTestApp(t, f)
	if code := ta.run("attachment", "delete", "at0000000000000001"); code != 0 || !strings.Contains(ta.out.String(), `deleted image 10 "Queue" from app pr:7 (round 1): at0000000000000001`) {
		t.Fatalf("attachment delete: %d %q %s", code, ta.out.String(), ta.errb.String())
	}
	if calls := f.CallsOf("attachments.delete"); len(calls) != 1 || calls[0].Path["id"] != "at0000000000000001" {
		t.Fatalf("delete calls: %+v", calls)
	}
	for _, args := range [][]string{{"attachment"}, {"attachment", "delete"}, {"attachment", "remove", "x"}} {
		if code := newTestApp(t, f).run(args...); code != ExitUsage {
			t.Errorf("%v: %d", args, code)
		}
	}

	for _, cmd := range []string{"approve", "decline"} {
		if code := newTestApp(t, f).run(cmd, "--project", "app", "--pr", "7"); code != ExitUsage {
			t.Errorf("pitlane %s exists: %d", cmd, code)
		}
	}
	ta = newTestApp(t, f)
	if code := ta.run("approvals", "--project", "app"); code != 0 || !strings.Contains(ta.out.String(), "feat: dark mode") ||
		!strings.Contains(ta.out.String(), "decide in the web UI: "+f.URL+"/approvals") {
		t.Fatalf("list: %d %s", code, ta.out.String())
	}
}

func TestApprovalWithdraw(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["approvals.withdraw"] = api.Approval{Project: "app", Subject: "pr:7", State: api.ApprovalDraft, Round: 1}
	ta := newTestApp(t, f)
	if code := ta.run("approvals", "withdraw", "--project", "app", "--pr", "7", "--reason", "too early", "--json"); code != 0 {
		t.Fatalf("withdraw: %d %s", code, ta.errb.String())
	}
	var req api.WithdrawRequest
	calls := f.CallsOf("approvals.withdraw")
	if len(calls) != 1 || calls[0].Path["project"] != "app" || calls[0].Path["subject"] != "pr:7" || json.Unmarshal(calls[0].Body, &req) != nil || req.Reason != "too early" {
		t.Fatalf("withdraw calls: %+v", calls)
	}
	var draft api.Approval
	if err := json.Unmarshal([]byte(ta.out.String()), &draft); err != nil || draft.State != api.ApprovalDraft {
		t.Fatalf("withdraw output: %s", ta.out.String())
	}
	f.Canned["approvals.list"] = []api.Approval{approvalAt(api.ApprovalPending, true)}
	ta = newTestApp(t, f)
	if code := ta.run("approvals", "--state", "stale"); code != 0 || !strings.Contains(ta.out.String(), "pending (stale)") || strings.Contains(ta.out.String(), "decide in") ||
		f.CallsOf("approvals.list")[0].Query["state"][0] != "stale" {
		t.Fatalf("stale: %d %s", code, ta.out.String())
	}
}
