package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// TestIssueDeps: an agent records and removes dependencies over HTTP and sees both directions in
// issues.get and issues.list; ready and blocked filter the list; a read login writes none; an
// issue of a project the caller may not read is not_found as one that does not exist, and one it
// may read in another project is refused; events carry keys, never titles.
func TestIssueDeps(t *testing.T) {
	h := newHarness(t)
	h.applyIssues("read")
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Issues: &api.IssuesSpec{Key: "SEC", Expose: "operate"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	h.call("POST", "/v1/projects/secret/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	reader := h.token("viewer", "read")
	agent := h.token("coder-tok", "submit")
	op := h.token("ops", "operate")
	for _, title := range []string{"Merge the base first", "Waits for the base", "Release"} {
		h.call("POST", "/v1/projects/demo/issues", agent, api.IssueCreate{Title: title}, &api.Issue{})
	}
	h.call("POST", "/v1/projects/secret/issues", op, api.IssueCreate{Title: "hidden plan"}, &api.Issue{})

	var is api.Issue
	h.call("POST", "/v1/issues/DEMO-2/blocked_by", agent, api.IssueBlockRequest{Issue: "demo-1"}, &is)
	if len(is.BlockedBy) != 1 || is.BlockedBy[0].Key != "DEMO-1" || is.BlockedBy[0].Title != "Merge the base first" || is.BlockedByOpen != 1 {
		t.Fatalf("blocked: %+v", is)
	}
	h.call("POST", "/v1/issues/DEMO-3/blocked_by", agent, api.IssueBlockRequest{Issue: "DEMO-2"}, &api.Issue{})
	e, _ := h.fail("POST", "/v1/issues/DEMO-1/blocked_by", agent, api.IssueBlockRequest{Issue: "DEMO-3"}, api.CodeConflict)
	if !strings.Contains(e.Message, "DEMO-1 → DEMO-3 → DEMO-2 → DEMO-1") {
		t.Fatalf("loop: %+v", e)
	}
	h.fail("POST", "/v1/issues/DEMO-2/blocked_by", agent, api.IssueBlockRequest{}, api.CodeBadRequest)
	h.fail("POST", "/v1/issues/DEMO-2/blocked_by", agent, api.IssueBlockRequest{Issue: "nope"}, api.CodeBadRequest)

	// Another project: hidden as missing below its expose; refused at or above it.
	hidden, _ := h.fail("POST", "/v1/issues/DEMO-2/blocked_by", agent, api.IssueBlockRequest{Issue: "SEC-1"}, api.CodeNotFound)
	missing, _ := h.fail("POST", "/v1/issues/DEMO-2/blocked_by", agent, api.IssueBlockRequest{Issue: "SEC-9"}, api.CodeNotFound)
	if hidden.Message != "issue SEC-1 not found" || hidden.Next != missing.Next {
		t.Fatalf("hidden %+v, missing %+v", hidden, missing)
	}
	h.fail("POST", "/v1/issues/DEMO-2/blocked_by", op, api.IssueBlockRequest{Issue: "SEC-1"}, api.CodeBadRequest)

	// A read login sees them (expose read) and changes none.
	var got api.Issue
	h.call("GET", "/v1/issues/DEMO-1", reader, nil, &got)
	if len(got.Blocks) != 1 || got.Blocks[0].Key != "DEMO-2" || got.Blocks[0].Status != api.IssueTodo {
		t.Fatalf("the blocker: %+v", got)
	}
	h.fail("POST", "/v1/issues/DEMO-1/blocked_by", reader, api.IssueBlockRequest{Issue: "DEMO-3"}, api.CodeForbidden)
	h.fail("DELETE", "/v1/issues/DEMO-2/blocked_by?issue=DEMO-1", reader, nil, api.CodeForbidden)

	keys := func(q string) []string {
		var l api.IssueList
		h.call("GET", "/v1/issues?project=demo"+q, reader, nil, &l)
		var out []string
		for _, is := range l.Issues {
			out = append(out, is.Key)
		}
		return out
	}
	if b, r := strings.Join(keys("&deps=blocked"), ","), strings.Join(keys("&deps=ready"), ","); b != "DEMO-2,DEMO-3" && b != "DEMO-3,DEMO-2" || r != "DEMO-1" {
		t.Fatalf("blocked %s, ready %s", b, r)
	}
	h.fail("GET", "/v1/issues?deps=soon", reader, nil, api.CodeBadRequest)

	// Done: its dependent is ready.
	done := api.IssueDone
	h.call("POST", "/v1/issues/DEMO-1", agent, api.IssueUpdate{Status: &done}, &api.Issue{})
	if r := strings.Join(keys("&deps=ready"), ","); r != "DEMO-2" {
		t.Fatalf("ready after done: %s", r)
	}
	h.call("DELETE", "/v1/issues/DEMO-3/blocked_by?issue=DEMO-2", agent, nil, &is)
	if len(is.BlockedBy) != 0 {
		t.Fatalf("removed: %+v", is)
	}
	h.fail("DELETE", "/v1/issues/DEMO-3/blocked_by?issue=DEMO-2", agent, nil, api.CodeNotFound)

	var evs []api.Event
	h.call("GET", "/v1/events/list?types=issue.linked,issue.ready", h.admin, nil, &evs)
	b, _ := json.Marshal(evs)
	if strings.Contains(string(b), "Merge the base") || strings.Contains(string(b), "hidden plan") || !strings.Contains(string(b), `"issue.ready"`) {
		t.Fatalf("events: %s", b)
	}
}
