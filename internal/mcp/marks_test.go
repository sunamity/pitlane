package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// approvals_wait returns the decision's marks and saves its marked screenshots as local files
// the agent reads, naming them in marked_files.
func TestApprovalsWaitMarks(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	markedDir := filepath.Join(cache, "pitlane", "marked")
	f := clienttest.New()
	defer f.Close()
	s := start(t, fakeClient(f))
	s.rpc(1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	marks := []api.ApprovalMark{{N: 1, Attachment: "at0000000000000001", Shape: api.MarkRect, X: 0.1, Y: 0.2, W: 0.3, H: 0.4,
		Text: "The review link hangs there", Screenshot: `"Inbox" (after, dark)`}}
	marked := []api.MarkedImage{{Attachment: "at0000000000000001", Screenshot: `"Inbox" (after, dark)`, Marks: []int{1}, Path: api.MarkedPath("at0000000000000001", 2)}}
	f.Canned["approvals.get"] = api.Approval{Project: "app", Subject: "branch:agent/inbox", State: api.ApprovalChangesRequested, Round: 1,
		Decision: &api.ApprovalDecision{Decision: api.ApprovalChangesRequested, By: "owner", Marks: marks, Marked: marked},
		History: []api.ApprovalEntry{{Seq: 1, Kind: api.EntryRequested, Round: 1, By: "agent"},
			{Seq: 2, Kind: api.EntryDecided, Round: 1, By: "owner", Decision: api.ApprovalChangesRequested, Marks: marks, Marked: marked}}}
	f.Canned["attachments.marked"] = []byte("\x89PNG\r\n\x1a\nmarked")
	v, isErr := s.tool(2, "approvals_wait", map[string]any{"project": "app", "subject": "branch:agent/inbox", "wait_seconds": 0})
	if isErr {
		t.Fatalf("wait: %v", v)
	}
	d := v["decision"].(map[string]any)
	m := d["marks"].([]any)[0].(map[string]any)
	if m["n"] != float64(1) || m["text"] != "The review link hangs there" || m["screenshot"] != `"Inbox" (after, dark)` || m["attachment"] != "at0000000000000001" {
		t.Fatalf("mark: %v", m)
	}
	files := v["marked_files"].([]any)
	file := files[0].(map[string]any)
	path := file["path"].(string)
	if len(files) != 1 || filepath.Dir(path) != markedDir {
		t.Fatalf("marked files: %v", files)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(b), "marked") {
		t.Fatalf("the saved file: %q %v", b, err)
	}
	if !strings.Contains(v["next"].(string), "each numbered mark") {
		t.Errorf("next: %v", v["next"])
	}
	if tl, _ := toolByName("approvals_wait"); !strings.Contains(tl.Description, "marked_files") {
		t.Errorf("approvals_wait does not say what marks are: %s", tl.Description)
	}
	// attachments.marked serves bytes, like attachments.get: no MCP tool of its own.
	if _, ok := toolByName("attachments_marked"); ok {
		t.Error("attachments_marked is a tool")
	}
}
