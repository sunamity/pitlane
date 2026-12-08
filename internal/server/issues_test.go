package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/color"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// applyIssues applies project demo with issues.expose (default submit when "").
func (h *harness) applyIssues(expose string) {
	h.t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if expose != "" {
		spec.Issues = &api.IssuesSpec{Expose: expose}
	}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
}

// uploadIssue posts a raw attachment to an issue with query metadata.
func (h *harness) uploadIssue(token, key string, q url.Values, body []byte) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest("POST", h.ts.URL+"/v1/issues/"+key+"/attachments?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	return h.send(req)
}

// TestIssues: an agent files, updates, comments on, attaches to and links an issue; "me" is its
// agent session; a read login sees nothing below issues.expose and writes nothing at all; a lost
// update is refused; attachments follow the issue's visibility; events carry no text.
func TestIssues(t *testing.T) {
	h := newHarness(t)
	h.applyIssues("")
	reader := h.token("viewer", "read")
	agent := h.token("coder-tok", "submit")
	other := h.token("other-agent", "submit")

	var is api.Issue
	h.call("POST", "/v1/projects/demo/issues", agent, api.IssueCreate{Title: "Dark mode toggle", Body: "Add a **toggle**.", Priority: "high",
		Labels: []string{"ui"}, Assignee: "me", AgentLabels: map[string]string{"agent": "coder", "session": "s1", "link": "https://agents.example.com/s1"}}, &is)
	if is.Key != "DEMO-1" || is.Assignee == nil || is.Assignee.Kind != api.AssignAgent || is.Assignee.Session != "s1" || is.CreatedBy != "coder-tok" ||
		is.Status != api.IssueTodo || is.Notice == "" {
		t.Fatalf("created: %+v", is)
	}
	var mine api.Issue
	h.call("POST", "/v1/projects/demo/issues", other, api.IssueCreate{Title: "Second", Assignee: "me"}, &mine)
	if mine.Key != "DEMO-2" || mine.Assignee.Kind != api.AssignPerson || mine.Assignee.Name != "other-agent" {
		t.Fatalf("me without agent labels: %+v", mine.Assignee)
	}

	// Read logins: below issues.expose (submit) nothing; never a write.
	// By key, an issue it may not see does not exist for it, as one that does not exist at all:
	// the key does not tell its project. Where it names the project (which every login may
	// read), it is told why.
	hidden, _ := h.fail("GET", "/v1/issues/DEMO-1", reader, nil, api.CodeNotFound)
	missing, _ := h.fail("GET", "/v1/issues/DEMO-99", agent, nil, api.CodeNotFound)
	if hidden.Message != "issue DEMO-1 not found" || hidden.Next != missing.Next {
		t.Fatalf("hidden %+v, missing %+v", hidden, missing)
	}
	h.fail("GET", "/v1/issues?project=demo", reader, nil, api.CodeForbidden)
	h.fail("GET", "/v1/projects/demo/issues/1", reader, nil, api.CodeForbidden)
	var none api.IssueList
	if h.call("GET", "/v1/issues", reader, nil, &none); len(none.Issues) != 0 {
		t.Fatalf("read lists: %+v", none)
	}
	h.fail("POST", "/v1/projects/demo/issues", reader, api.IssueCreate{Title: "x"}, api.CodeForbidden)

	// Reads by key (any case) and by number.
	var got api.Issue
	h.call("GET", "/v1/issues/demo-1", agent, nil, &got)
	if got.Key != "DEMO-1" || got.Body != "Add a **toggle**." || len(got.Activity) != 1 {
		t.Fatalf("get: %+v", got)
	}
	h.call("GET", "/v1/projects/demo/issues/2", agent, nil, &got)
	if got.Key != "DEMO-2" {
		t.Fatalf("get by number: %+v", got)
	}
	h.fail("GET", "/v1/issues/DEMO-9", agent, nil, api.CodeNotFound)
	h.fail("GET", "/v1/issues/NOPE-1", agent, nil, api.CodeNotFound)
	h.fail("GET", "/v1/issues/1", agent, nil, api.CodeBadRequest)
	h.fail("GET", "/v1/projects/demo/issues/x", agent, nil, api.CodeBadRequest)

	// Update: one entry per field; a stale revision is refused.
	status, add := api.IssueInProgress, []string{"a11y"}
	var u api.Issue
	h.call("POST", "/v1/issues/DEMO-1", agent, api.IssueUpdate{Status: &status, AddLabels: add, Revision: 1}, &u)
	if u.Status != api.IssueInProgress || u.Revision != 2 || len(u.Activity) != 3 || strings.Join(u.Labels, ",") != "ui,a11y" {
		t.Fatalf("update: %+v", u)
	}
	h.fail("POST", "/v1/issues/DEMO-1", agent, api.IssueUpdate{Status: &status, Revision: 1}, api.CodeConflict)
	nobody := "none"
	var un api.Issue
	h.call("POST", "/v1/issues/DEMO-1", agent, api.IssueUpdate{Assignee: &nobody}, &un)
	if un.Assignee != nil || un.Activity[len(un.Activity)-1].Kind != api.ActAssignee {
		t.Fatalf("unassigned: %+v", un.Assignee)
	}

	// Comments and attachments: on the body, and on a comment.
	var cm api.IssueActivity
	h.call("POST", "/v1/issues/DEMO-1/comments", agent, api.IssueComment{Body: "Screenshot below."}, &cm)
	if cm.Kind != api.ActComment || cm.Seq == 0 {
		t.Fatalf("comment: %+v", cm)
	}
	shot := pngOf(color.White)
	resp, data := h.uploadIssue(agent, "DEMO-1", url.Values{"comment": {itoa(cm.Seq)}, "variant": {"dark"}, "caption": {"Settings"}}, shot)
	var at api.Attachment
	if resp.StatusCode != 200 || json.Unmarshal(data, &at) != nil || at.Subject != "issue:1" || at.Round != cm.Seq || at.ContentType != "image/png" {
		t.Fatalf("attach to a comment: %d %s", resp.StatusCode, data)
	}
	if resp, data := h.uploadIssue(agent, "DEMO-1", url.Values{"comment": {"1"}}, shot); resp.StatusCode != 400 {
		t.Fatalf("attach to the created entry: %d %s", resp.StatusCode, data)
	}
	resp, data = h.uploadIssue(agent, "DEMO-1", url.Values{"url": {"https://preview.example.com/1"}}, nil)
	var preview api.Attachment
	if resp.StatusCode != 200 || json.Unmarshal(data, &preview) != nil {
		t.Fatalf("a link on the body: %d %s", resp.StatusCode, data)
	}
	if resp, _ := h.uploadIssue(reader, "DEMO-1", nil, shot); resp.StatusCode != 403 {
		t.Fatalf("read attaches: %d", resp.StatusCode)
	}
	h.call("GET", "/v1/issues/DEMO-1", agent, nil, &got)
	if len(got.Attachments) != 2 || got.Attachments[0].Round != 0 || got.Attachments[1].ID != at.ID || got.Comments != 1 {
		t.Fatalf("attachments: %+v", got.Attachments)
	}
	resp, data = h.do("GET", "/v1/attachments/"+at.ID, agent, nil)
	if resp.StatusCode != 200 || !bytes.Equal(data, shot) || resp.Header.Get("Content-Security-Policy") != attachmentCSP {
		t.Fatalf("attachments.get: %d", resp.StatusCode)
	}
	h.fail("GET", "/v1/attachments/"+at.ID, reader, nil, api.CodeNotFound)
	h.fail("DELETE", "/v1/attachments/"+at.ID, other, nil, api.CodeForbidden)
	h.call("DELETE", "/v1/attachments/"+at.ID, agent, nil, &api.Attachment{})

	// Links.
	var l api.IssueLink
	h.call("POST", "/v1/issues/DEMO-1/links", agent, api.IssueLinkRequest{Kind: "pr", Ref: "12"}, &l)
	if l.Ref != "pr:12" || l.Source != api.LinkManual || l.By != "coder-tok" {
		t.Fatalf("link: %+v", l)
	}
	h.fail("POST", "/v1/issues/DEMO-1/links", agent, api.IssueLinkRequest{Kind: "job", Ref: "jnope"}, api.CodeNotFound)
	h.call("DELETE", "/v1/issues/DEMO-1/links?kind=pr&ref=pr:12", agent, nil, nil)
	h.fail("DELETE", "/v1/issues/DEMO-1/links?kind=pr&ref=pr:12", agent, nil, api.CodeNotFound)

	// Lists, filtered.
	var list api.IssueList
	h.call("GET", "/v1/issues?project=demo&assignee=me", other, nil, &list)
	if len(list.Issues) != 1 || list.Issues[0].Key != "DEMO-2" || list.Issues[0].Body != "" {
		t.Fatalf("assignee=me: %+v", list)
	}
	h.call("GET", "/v1/issues?label=a11y&status=in_progress,todo", agent, nil, &list)
	if len(list.Issues) != 1 || list.Issues[0].Key != "DEMO-1" {
		t.Fatalf("label filter: %+v", list)
	}
	h.fail("GET", "/v1/issues?status=doing", agent, nil, api.CodeBadRequest)
	// Pages, and the latest activity.
	var first, second api.IssueList
	h.call("GET", "/v1/issues?limit=1", agent, nil, &first)
	if len(first.Issues) != 1 || first.Next == "" {
		t.Fatalf("first page: %+v", first)
	}
	h.call("GET", "/v1/issues?limit=1&cursor="+first.Next, agent, nil, &second)
	if len(second.Issues) != 1 || second.Issues[0].Key == first.Issues[0].Key || second.Next != "" {
		t.Fatalf("second page: %+v", second)
	}
	for _, bad := range []string{"nope", base64.RawURLEncoding.EncodeToString([]byte("[1]"))} { // a short one is no start of the list
		if e, _ := h.fail("GET", "/v1/issues?cursor="+bad, agent, nil, api.CodeBadRequest); e.Next == "" {
			t.Errorf("cursor %q: no next step: %+v", bad, e)
		}
	}
	var latest api.Issue
	h.call("GET", "/v1/issues/DEMO-1?activity_limit=2", agent, nil, &latest)
	if len(latest.Activity) != 2 || !latest.EarlierActivity {
		t.Fatalf("latest activity: %+v", latest.Activity)
	}
	h.call("GET", "/v1/projects/demo/issues/1?activity_limit=2&before="+itoa(latest.Activity[0].Seq), agent, nil, &latest)
	if len(latest.Activity) != 2 || latest.Activity[1].Seq != latest.Activity[0].Seq+1 {
		t.Fatalf("earlier activity: %+v", latest.Activity)
	}

	// Import is for admins.
	imp := api.IssueImport{Title: "Imported", CreatedBy: "lead@example.com", CreatedAt: time.Now(), External: api.IssueExternal{System: "tracker", ID: "x1"}}
	h.fail("POST", "/v1/projects/demo/issues/import", agent, imp, api.CodeForbidden)
	var res api.IssueImportResult
	h.call("POST", "/v1/projects/demo/issues/import", h.admin, imp, &res)
	if !res.Created || res.Issue.Key != "DEMO-3" {
		t.Fatalf("import: %+v", res)
	}

	// Events carry no text.
	var evs []api.Event
	h.call("GET", "/v1/events/list?types=issue.created,issue.updated,issue.commented,issue.linked,attachment.added,attachment.deleted", reader, nil, &evs)
	if len(evs) < 8 {
		t.Fatalf("events: %+v", evs)
	}
	b, _ := json.Marshal(evs)
	for _, text := range []string{"Dark mode", "toggle", "Screenshot", "Settings", "a11y"} {
		if strings.Contains(string(b), text) {
			t.Errorf("events carry %q: %s", text, b)
		}
	}

	// issues.expose: read lets read logins in (still no writes); operate keeps submit out.
	h.applyIssues("read")
	h.call("GET", "/v1/issues/DEMO-1", reader, nil, &got)
	h.call("GET", "/v1/issues", reader, nil, &list)
	if len(list.Issues) != 3 {
		t.Fatalf("read lists with expose read: %+v", list)
	}
	h.fail("POST", "/v1/issues/DEMO-1/comments", reader, api.IssueComment{Body: "x"}, api.CodeForbidden)
	h.applyIssues("operate")
	h.fail("GET", "/v1/issues/DEMO-1", agent, nil, api.CodeNotFound)
	h.fail("POST", "/v1/issues/DEMO-1/comments", agent, api.IssueComment{Body: "x"}, api.CodeNotFound)
	h.fail("DELETE", "/v1/issues/DEMO-1/links?kind=pr&ref=pr:1", agent, nil, api.CodeNotFound)
	h.fail("GET", "/v1/attachments/"+preview.ID, agent, nil, api.CodeNotFound)
	h.fail("POST", "/v1/projects/demo/issues", agent, api.IssueCreate{Title: "x"}, api.CodeForbidden)
	h.fail("GET", "/v1/projects/demo/issues/1", agent, nil, api.CodeForbidden)
}

// A job submitted with the label issue=<KEY-N> is linked to that issue (source auto); a label
// naming no issue leaves the job as it is.
func TestIssueJobLink(t *testing.T) {
	h := newHarness(t)
	h.applyIssues("")
	agent := h.token("coder-tok", "submit")
	h.call("POST", "/v1/projects/demo/issues", agent, api.IssueCreate{Title: "t"}, &api.Issue{})
	src := gittest.New(t)
	commit := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", agent, src.Bundle("HEAD"), &api.UploadResult{})
	var res, plain api.SubmitResult
	h.call("POST", "/v1/jobs", agent, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, Labels: map[string]string{"issue": "demo-1"}}, &res)
	h.call("POST", "/v1/jobs", agent, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, Labels: map[string]string{"issue": "#1234"},
		DedupeKey: ptrTo("other")}, &plain)
	if plain.Job.ID == "" {
		t.Fatalf("a label naming no issue: %+v", plain)
	}
	var is api.Issue
	h.call("GET", "/v1/issues/DEMO-1", agent, nil, &is)
	if len(is.Links) != 1 || is.Links[0].Kind != api.LinkJob || is.Links[0].Ref != res.Job.ID || is.Links[0].Source != api.LinkAuto {
		t.Fatalf("links: %+v", is.Links)
	}
	// A submission that joins the job links it to its own issue too.
	h.call("POST", "/v1/projects/demo/issues", agent, api.IssueCreate{Title: "t2"}, &api.Issue{})
	var joined api.SubmitResult
	h.call("POST", "/v1/jobs", agent, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, Labels: map[string]string{"issue": "DEMO-2"}}, &joined)
	h.call("GET", "/v1/issues/DEMO-2", agent, nil, &is)
	if !joined.Joined || len(is.Links) != 1 || is.Links[0].Ref != res.Job.ID {
		t.Fatalf("joined: %v %+v", joined.Joined, is.Links)
	}
}

// TestIssueFacets: the labels and assignees of the issues the caller may read, counted once per
// issue whatever the label's case, an agent's sessions as the agent, open issues unless the
// status says otherwise; a project the caller may not read is left out, or refused by name.
func TestIssueFacets(t *testing.T) {
	h := newHarness(t)
	h.applyIssues("")
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Issues: &api.IssuesSpec{Key: "OPS", Expose: api.ScopeOperate},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	h.call("POST", "/v1/projects/ops/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	dev := h.token("dev-a", "submit")
	agent := func(session string) map[string]string { return map[string]string{"agent": "coder", "session": session} }
	for _, c := range []api.IssueCreate{
		{Title: "one", Labels: []string{"ui", "bug"}, Assignee: "me", AgentLabels: agent("s1")},
		{Title: "two", Labels: []string{"UI"}, Assignee: "me", AgentLabels: agent("s2")},
		{Title: "three", Labels: []string{"api"}, Assignee: "me"},
		{Title: "closed", Labels: []string{"old"}, Status: api.IssueDone, Assignee: "dev-b"},
	} {
		h.call("POST", "/v1/projects/demo/issues", dev, c, &api.Issue{})
	}
	h.call("POST", "/v1/projects/ops/issues", h.admin, api.IssueCreate{Title: "hidden", Labels: []string{"secret"}, Assignee: "ops-person"}, &api.Issue{})

	var f api.IssueFacets
	h.call("GET", "/v1/issues/facets", dev, nil, &f)
	labels := map[string]int{}
	for _, l := range f.Labels {
		labels[strings.ToLower(l.Label)] = l.Count
	}
	if len(f.Labels) != 3 || labels["ui"] != 2 || labels["bug"] != 1 || labels["api"] != 1 || f.Labels[0].Count != 2 {
		t.Fatalf("labels: %+v", f.Labels)
	}
	if len(f.Assignees) != 2 || f.Assignees[0].Count != 2 || f.Assignees[0].Assignee != (api.Assignee{Kind: api.AssignAgent, Agent: "coder"}) ||
		f.Assignees[1].Assignee != (api.Assignee{Kind: api.AssignPerson, Name: "dev-a"}) {
		t.Fatalf("assignees: %+v", f.Assignees)
	}
	h.call("GET", "/v1/issues/facets?status=closed", dev, nil, &f)
	if len(f.Labels) != 1 || f.Labels[0] != (api.LabelCount{Label: "old", Count: 1}) || len(f.Assignees) != 1 || f.Assignees[0].Assignee.Name != "dev-b" {
		t.Fatalf("closed: %+v", f)
	}
	// The admin reads both projects; one names its project.
	h.call("GET", "/v1/issues/facets?project=ops", h.admin, nil, &f)
	if len(f.Labels) != 1 || f.Labels[0].Label != "secret" || len(f.Assignees) != 1 {
		t.Fatalf("ops: %+v", f)
	}
	h.fail("GET", "/v1/issues/facets?project=ops", dev, nil, api.CodeForbidden)
	h.fail("GET", "/v1/issues/facets?status=bogus", dev, nil, api.CodeBadRequest)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func ptrTo[T any](v T) *T { return &v }
