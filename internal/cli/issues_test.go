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

func cannedIssue() api.Issue {
	now := time.Now()
	return api.Issue{Project: "web-app", Number: 12, Key: "WEB-12", Title: "Dark mode toggle", Body: "Add a **toggle**.", Status: api.IssueInProgress,
		Priority: api.PriorityHigh, Labels: []string{"ui"}, Assignee: &api.Assignee{Kind: api.AssignAgent, Agent: "coder", Session: "s1"},
		CreatedBy: "coder-tok", CreatedAt: now, UpdatedAt: now, Revision: 2, Comments: 1,
		Links: []api.IssueLink{{Kind: api.LinkPR, Ref: "pr:1941", Source: api.LinkManual, By: "coder-tok"}},
		Activity: []api.IssueActivity{
			{Seq: 1, Kind: api.ActCreated, By: "coder-tok", At: now},
			{Seq: 2, Kind: api.ActStatus, By: "coder-tok", At: now, Data: map[string]any{"from": "todo", "to": "in_progress"}},
			{Seq: 3, Kind: api.ActComment, By: "dev@example.com", At: now, Body: "Reproduced on build-box."},
		}}
}

// issue create sends the title, body, labels, "me" and the agent labels; update sends only the
// flags given; view prints the body, links and activity; list prints a table.
func TestIssueCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["issues.create"] = cannedIssue()
	f.Canned["issues.update"] = cannedIssue()
	f.Canned["issues.get"] = cannedIssue()
	f.Canned["issues.list"] = api.IssueList{Issues: []api.Issue{cannedIssue()}, Next: "c2"}
	f.Canned["issues.comment"] = api.IssueActivity{Seq: 4, Kind: api.ActComment}
	f.Canned["issues.attach"] = api.Attachment{ID: "at0000000000000001", Kind: api.AttachImage, Subject: "issue:12", Round: 4, Size: 10}
	f.Canned["issues.link"] = api.IssueLink{Kind: api.LinkPR, Ref: "pr:12", Source: api.LinkManual}
	dir := t.TempDir()
	body := filepath.Join(dir, "body.md")
	os.WriteFile(body, []byte("Add a **toggle**."), 0o644)

	ta := newTestApp(t, f)
	ta.env["PITLANE_AGENT"], ta.env["PITLANE_SESSION"] = "coder", "s1"
	if code := ta.run("issue", "create", "--project", "web-app", "--title", "Dark mode toggle", "--body-file", body, "--label", "ui,web", "--priority", "high",
		"--assignee", "me"); code != 0 || !strings.Contains(ta.out.String(), "created WEB-12: Dark mode toggle") {
		t.Fatalf("create: %d %s %s", code, ta.out.String(), ta.errb.String())
	}
	var cr api.IssueCreate
	call := f.CallsOf("issues.create")[0]
	json.Unmarshal(call.Body, &cr)
	if call.Path["project"] != "web-app" || cr.Body != "Add a **toggle**." || strings.Join(cr.Labels, ",") != "ui,web" || cr.Assignee != "me" ||
		cr.AgentLabels["agent"] != "coder" || cr.AgentLabels["session"] != "s1" || cr.Priority != "high" {
		t.Fatalf("create request: %+v", cr)
	}
	if code := newTestApp(t, f).run("issue", "create", "--project", "web-app"); code != ExitUsage {
		t.Errorf("create without a title: %d", code)
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "update", "WEB-12", "--status", "done", "--add-label", "a11y", "--assignee", "none"); code != 0 {
		t.Fatalf("update: %d %s", code, ta.errb.String())
	}
	call = f.CallsOf("issues.update")[0]
	var raw map[string]any
	json.Unmarshal(call.Body, &raw)
	if call.Path["key"] != "WEB-12" || raw["status"] != "done" || raw["assignee"] != "none" || raw["title"] != nil || raw["labels"] != nil || raw["body"] != nil ||
		raw["add_labels"].([]any)[0] != "a11y" {
		t.Fatalf("update request: %s", call.Body)
	}
	if code := newTestApp(t, f).run("issue", "update", "WEB-12"); code != ExitUsage {
		t.Errorf("an update without changes: %d", code)
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "view", "WEB-12"); code != 0 {
		t.Fatalf("view: %d %s", code, ta.errb.String())
	}
	for _, want := range []string{"WEB-12 · Dark mode toggle", "Add a **toggle**.", "pr pr:1941", "status todo → in_progress", "Reproduced on build-box.", "coder/s1"} {
		if !strings.Contains(ta.out.String(), want) {
			t.Errorf("view lacks %q: %s", want, ta.out.String())
		}
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "list", "--project", "web-app", "--status", "all", "--label", "ui", "--assignee", "me", "--search", "dark"); code != 0 ||
		!strings.Contains(ta.out.String(), "WEB-12") || !strings.Contains(ta.out.String(), "in_progress") {
		t.Fatalf("list: %d %s", code, ta.out.String())
	}
	if q := f.CallsOf("issues.list")[0].Query; q["status"][0] != "all" || q["label"][0] != "ui" || q["assignee"][0] != "me" || q["q"][0] != "dark" {
		t.Fatalf("list query: %v", q)
	}
	if !strings.Contains(ta.out.String(), "--cursor c2") {
		t.Errorf("list does not say there is more: %s", ta.out.String())
	}
	// --all follows the cursors; --cursor asks for one page.
	g := clienttest.New()
	defer g.Close()
	second := cannedIssue()
	second.Key = "WEB-13"
	g.Sequences["issues.list"] = []any{api.IssueList{Issues: []api.Issue{cannedIssue()}, Next: "c2"}, api.IssueList{Issues: []api.Issue{second}}}
	ta = newTestApp(t, g)
	if code := ta.run("issue", "list", "--all", "--json"); code != 0 {
		t.Fatalf("list --all: %d %s", code, ta.errb.String())
	}
	var all api.IssueList
	json.Unmarshal([]byte(ta.out.String()), &all)
	calls := g.CallsOf("issues.list")
	if len(all.Issues) != 2 || all.Next != "" || len(calls) != 2 || calls[0].Query["cursor"] != nil || calls[1].Query["cursor"][0] != "c2" {
		t.Fatalf("list --all: %+v %+v", all, calls)
	}
	if code := newTestApp(t, f).run("issue", "list", "--cursor", "c2"); code != 0 || f.CallsOf("issues.list")[1].Query["cursor"][0] != "c2" {
		t.Fatalf("list --cursor: %d", code)
	}
	if code := newTestApp(t, f).run("issue", "list", "--cursor", "c2", "--all"); code != ExitUsage {
		t.Errorf("--cursor with --all: %d", code)
	}
	if code := newTestApp(t, f).run("issue", "view", "WEB-12", "--before", "3", "--activity-limit", "2"); code != 0 {
		t.Fatal(code)
	}
	if q := f.CallsOf("issues.get")[1].Query; q["before"][0] != "3" || q["activity_limit"][0] != "2" {
		t.Fatalf("view paging: %v", q)
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "comment", "WEB-12", "--body", "Fixed in #1941"); code != 0 || !strings.Contains(ta.out.String(), "#4") {
		t.Fatalf("comment: %d %s", code, ta.out.String())
	}
	shot := filepath.Join(dir, "a.png")
	os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\nxx"), 0o644)
	if code := newTestApp(t, f).run("issue", "attach", "WEB-12", "--comment", "4", "--image", shot, "--variant", "dark"); code != 0 {
		t.Fatal(code)
	}
	if call := f.CallsOf("issues.attach")[0]; call.Query["comment"][0] != "4" || call.Query["kind"][0] != "image" || string(call.Body) != "\x89PNG\r\n\x1a\nxx" {
		t.Fatalf("attach: %+v", call)
	}

	if code := newTestApp(t, f).run("issue", "link", "WEB-12", "--pr", "12"); code != 0 {
		t.Fatal(code)
	}
	var lr api.IssueLinkRequest
	if json.Unmarshal(f.CallsOf("issues.link")[0].Body, &lr); lr.Kind != "pr" || lr.Ref != "pr:12" {
		t.Fatalf("link: %+v", lr)
	}
	if code := newTestApp(t, f).run("issue", "unlink", "WEB-12", "--branch", "agent/x"); code != 0 {
		t.Fatal(code)
	}
	if q := f.CallsOf("issues.unlink")[0].Query; q["kind"][0] != "branch" || q["ref"][0] != "agent/x" {
		t.Fatalf("unlink: %v", q)
	}
	for _, args := range [][]string{{"issue"}, {"issue", "close", "WEB-12"}, {"issue", "link", "WEB-12"}, {"issue", "link", "WEB-12", "--pr", "1", "--job", "j1"}} {
		if code := newTestApp(t, f).run(args...); code != ExitUsage {
			t.Errorf("%v: %d", args, code)
		}
	}
}

// submit --issue checks the issue first and labels the job with its id; an unknown issue, or
// another project's, submits nothing.
func TestSubmitIssue(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["issues.get"] = cannedIssue()
	ta := newTestApp(t, f)
	if code := ta.run("submit", "--project", "web-app", "--scope", "full", "--commit", sha, "--issue", "web-12", "--detach"); code != 0 {
		t.Fatalf("submit: %d %s", code, ta.errb.String())
	}
	var req api.SubmitRequest
	json.Unmarshal(f.CallsOf("jobs.submit")[0].Body, &req)
	if f.CallsOf("issues.get")[0].Path["key"] != "web-12" || req.Labels[api.LabelIssue] != "WEB-12" {
		t.Fatalf("submit: %+v", req.Labels)
	}
	if code := newTestApp(t, f).run("submit", "--project", "other", "--scope", "full", "--commit", sha, "--issue", "WEB-12", "--detach"); code != ExitUsage ||
		len(f.CallsOf("jobs.submit")) != 1 {
		t.Fatalf("another project's issue: %d", code)
	}
	g := clienttest.New()
	defer g.Close()
	g.Errors["issues.get"] = api.E(api.CodeNotFound, "issues.list", "issue WEB-99 not found")
	if code := newTestApp(t, g).run("submit", "--project", "p", "--scope", "full", "--commit", sha, "--issue", "WEB-99", "--detach"); code != ExitUsage ||
		len(g.CallsOf("jobs.submit")) != 0 {
		t.Fatalf("an unknown issue: %d", code)
	}
}

// issue block and unblock send one request per --by; view shows both directions; list --blocked,
// --ready and issue ready filter; moving a blocked issue on warns and still updates.
func TestIssueDepCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	blocked := cannedIssue()
	blocked.BlockedBy = []api.IssueDep{{Key: "WEB-3", Number: 3, Title: "Merge the base", Status: api.IssueInReview},
		{Key: "WEB-4", Number: 4, Title: "Old route", Status: api.IssueCancelled}}
	blocked.Blocks = []api.IssueDep{{Key: "WEB-20", Number: 20, Title: "Release", Status: api.IssueTodo}}
	blocked.BlockedByOpen = 1
	blocked.Activity = append(blocked.Activity, api.IssueActivity{Seq: 4, Kind: api.ActBlockedBy, By: "coder-tok", Data: map[string]any{"issue": "WEB-3"}},
		api.IssueActivity{Seq: 5, Kind: api.ActBlockedBy, By: "coder-tok", Data: map[string]any{"issue": "WEB-9", "removed": true}})
	f.Canned["issues.block"] = blocked
	f.Canned["issues.unblock"] = cannedIssue()
	f.Canned["issues.get"] = blocked
	f.Canned["issues.update"] = blocked
	f.Canned["issues.list"] = api.IssueList{Issues: []api.Issue{blocked}}

	ta := newTestApp(t, f)
	if code := ta.run("issue", "block", "WEB-12", "--by", "WEB-3", "--by", "WEB-4"); code != 0 ||
		!strings.Contains(ta.out.String(), "WEB-12 waits for WEB-3, WEB-4") || !strings.Contains(ta.out.String(), "blocked by 1 open: WEB-3") {
		t.Fatalf("block: %d %s %s", code, ta.out.String(), ta.errb.String())
	}
	calls := f.CallsOf("issues.block")
	var br api.IssueBlockRequest
	if json.Unmarshal(calls[1].Body, &br); len(calls) != 2 || calls[0].Path["key"] != "WEB-12" || br.Issue != "WEB-4" {
		t.Fatalf("block requests: %+v", calls)
	}
	ta = newTestApp(t, f)
	if code := ta.run("issue", "unblock", "WEB-12", "--by", "WEB-3"); code != 0 || f.CallsOf("issues.unblock")[0].Query["issue"][0] != "WEB-3" {
		t.Fatalf("unblock: %d %s", code, ta.errb.String())
	}
	if code := newTestApp(t, f).run("issue", "block", "WEB-12"); code != ExitUsage {
		t.Errorf("block without --by: %d", code)
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "view", "WEB-12"); code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"blocked by (1 open):", "WEB-3  in_review · Merge the base", "WEB-4  cancelled · Old route", "blocks:", "WEB-20  todo · Release",
		"blocked by WEB-3", "no longer blocked by WEB-9"} {
		if !strings.Contains(ta.out.String(), want) {
			t.Errorf("view lacks %q: %s", want, ta.out.String())
		}
	}
	ta = newTestApp(t, f)
	if code := ta.run("issue", "view", "WEB-12", "--json"); code != 0 || !strings.Contains(ta.out.String(), `"blocked_by_open": 1`) {
		t.Fatalf("view --json: %s", ta.out.String())
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "list", "--blocked"); code != 0 || !strings.Contains(ta.out.String(), "BLOCKED BY") || !strings.Contains(ta.out.String(), "WEB-3") ||
		strings.Contains(ta.out.String(), "WEB-4") {
		t.Fatalf("list --blocked: %d %s", code, ta.out.String())
	}
	if code := newTestApp(t, f).run("issue", "list", "--ready"); code != 0 {
		t.Fatal(code)
	}
	if code := newTestApp(t, f).run("issue", "ready", "--project", "web-app"); code != 0 {
		t.Fatal(code)
	}
	ls := f.CallsOf("issues.list")
	if ls[0].Query["deps"][0] != api.DepsBlocked || ls[1].Query["deps"][0] != api.DepsReady || ls[2].Query["deps"][0] != api.DepsReady || ls[2].Query["project"][0] != "web-app" {
		t.Fatalf("list queries: %+v", ls)
	}
	if code := newTestApp(t, f).run("issue", "list", "--blocked", "--ready"); code != ExitUsage {
		t.Errorf("--blocked with --ready: %d", code)
	}

	ta = newTestApp(t, f)
	if code := ta.run("issue", "update", "WEB-12", "--status", "in_progress"); code != 0 || !strings.Contains(ta.errb.String(), "warning: WEB-12 is still blocked by WEB-3") {
		t.Fatalf("update of a blocked issue: %d %q", code, ta.errb.String())
	}
}
