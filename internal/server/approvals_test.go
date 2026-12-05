package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

const writeToken = "write-token-not-real"

// newApprovalHarness is newWorkHarness with a token that may comment on pull requests, and
// project demo's approval label.
func newApprovalHarness(t *testing.T, setup func(*Server)) (*harness, *vcstest.Fake) {
	t.Helper()
	gh := vcstest.New("example-org/app", workToken)
	gh.WriteToken = writeToken
	t.Cleanup(gh.Close)
	dir := t.TempDir()
	read, write := filepath.Join(dir, "github.token"), filepath.Join(dir, "github-write.token")
	for f, tok := range map[string]string{read: workToken, write: writeToken} {
		if err := os.WriteFile(f, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarnessSetup(t, Options{GitHubTokenFile: read, GitHubAPIURL: gh.URL, GitHubWriteTokenFile: write}, setup)
	h.applyVCS("operate")
	return h, gh
}

func (h *harness) applyVCS(expose string) {
	h.t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app", Expose: expose, ApprovalLabel: "needs-owner-ui"}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
}

// pngOf is a small real PNG of one color.
func pngOf(c color.Color) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for x := range 8 {
		for y := range 6 {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func approvalPath(subject, rest string) string {
	return "/v1/projects/demo/approvals/" + url.PathEscape(subject) + rest
}

// upload posts a raw attachment with query metadata.
func (h *harness) upload(token, subject string, q url.Values, body io.Reader) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest("POST", h.ts.URL+approvalPath(subject, "/attachments")+"?"+q.Encode(), body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	return h.send(req)
}

func (h *harness) attach(token, subject string, q url.Values, body []byte) api.Attachment {
	h.t.Helper()
	resp, data := h.upload(token, subject, q, bytes.NewReader(body))
	if resp.StatusCode != 200 {
		h.t.Fatalf("attach: %d %s", resp.StatusCode, data)
	}
	var a api.Attachment
	json.Unmarshal(data, &a)
	return a
}

// TestApprovals: an agent (submit) attaches screenshots and a preview link and asks for
// approval; read logins below vcs.expose see nothing, the agent sees its own; the owner
// (operate) decides the request it saw; the agent's long poll returns the decision; the
// decision is commented on the pull request with the write token.
func TestApprovals(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	reader := h.token("viewer", "read")
	agent := h.token("agent", "submit")
	stranger := h.token("other-agent", "submit")
	ops := h.token("owner", "operate")
	sha := strings.Repeat("a", 40)
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 7, Title: "feat: dark mode", Author: "dev-a", HeadRef: "feat/dark", HeadSHA: sha, BaseRef: "main", State: "open", Updated: time.Now()}}
	})
	p, err := h.srv.store.Project(context.Background(), api.DefaultOrg, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}

	light := h.attach(agent, "pr:7", url.Values{"variant": {"light"}, "role": {"after"}, "caption": {"Queue, light"}}, pngOf(color.White))
	if light.Kind != api.AttachImage || light.ContentType != "image/png" || light.UploadedBy != "agent" || light.Round != 1 {
		t.Fatalf("light: %+v", light)
	}
	// Multipart: metadata fields before the file.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	mw.WriteField("variant", "dark")
	mw.WriteField("caption", "Queue, dark")
	fw, _ := mw.CreateFormFile("file", "dark.png")
	fw.Write(pngOf(color.Black))
	mw.Close()
	req, _ := http.NewRequest("POST", h.ts.URL+approvalPath("pr:7", "/attachments"), &mp)
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, data := h.send(req)
	var dark api.Attachment
	if json.Unmarshal(data, &dark); resp.StatusCode != 200 || dark.Variant != "dark" || dark.Caption != "Queue, dark" || dark.ContentType != "image/png" {
		t.Fatalf("multipart: %d %s", resp.StatusCode, data)
	}
	preview := h.attach(agent, "pr:7", url.Values{"url": {"https://preview.example.com/pr-7"}}, nil)
	if preview.Kind != api.AttachPreview || preview.URL == "" || preview.Size != 0 {
		t.Fatalf("preview: %+v", preview)
	}

	// Refused: links that are not plain https, and files that are not the six types.
	for _, u := range []string{"http://preview.example.com", "https://u:p@preview.example.com", "javascript:alert(1)"} {
		resp, data := h.upload(agent, "pr:7", url.Values{"url": {u}}, nil)
		h.wantError(u, resp, data, api.CodeBadRequest)
	}
	for name, body := range map[string]string{
		"svg":  `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`,
		"html": "<!doctype html><script>alert(1)</script>",
		"heic": "\x00\x00\x00\x18ftypheic\x00\x00\x00\x00",
		"mkv":  "\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01\x42\x82\x88matroska",
	} {
		resp, data := h.upload(agent, "pr:7", url.Values{"kind": {"image"}}, strings.NewReader(body))
		h.wantError(name, resp, data, api.CodeUnsupportedType)
	}
	resp, data = h.upload(agent, "pr:7", url.Values{"kind": {"video"}}, bytes.NewReader(pngOf(color.White)))
	h.wantError("a png as a video", resp, data, api.CodeBadRequest)
	resp, data = h.upload(reader, "pr:7", nil, bytes.NewReader(pngOf(color.White)))
	h.wantError("read uploads", resp, data, api.CodeForbidden)

	// Request: the agent, with its session.
	var a api.Approval
	h.call("POST", approvalPath("pr:7", "/request"), agent, api.ApprovalRequest{Summary: "**Dark mode** for the queue",
		Labels: map[string]string{"agent": "coder", "session": "s1"}}, &a)
	// The agent (below vcs.expose) never sees what was synced from the host: the PR's title,
	// URL, branch and head.
	if a.State != api.ApprovalPending || a.PR != 7 || a.Title != "" || a.URL != "" || a.Branch != "" || a.HeadSHA != "" ||
		a.RequestSHA != sha || len(a.Attachments) != 3 || a.Agent == nil || a.Agent.Agent != "coder" || a.Notice == "" {
		t.Fatalf("requested: %+v", a)
	}
	var full api.Approval
	h.call("GET", approvalPath("pr:7", ""), ops, nil, &full)
	if full.Title != "feat: dark mode" || full.Branch != "feat/dark" || full.HeadSHA != sha || !strings.Contains(full.URL, "/pull/7") {
		t.Fatalf("the owner's view: %+v", full)
	}

	// Who sees it: below vcs.expose (operate) only the agent that asked.
	h.fail("GET", approvalPath("pr:7", ""), reader, nil, api.CodeForbidden)
	h.fail("GET", approvalPath("pr:7", ""), stranger, nil, api.CodeForbidden)
	// Joining another's approval below vcs.expose would make the stranger a participant: refused.
	resp, data = h.upload(stranger, "pr:7", url.Values{"url": {"https://preview.example.com/x"}}, nil)
	h.wantError("a stranger attaches", resp, data, api.CodeForbidden)
	h.fail("POST", approvalPath("pr:7", "/request"), stranger, api.ApprovalRequest{Summary: "mine now"}, api.CodeForbidden)
	h.fail("GET", "/v1/attachments/"+light.ID, reader, nil, api.CodeForbidden)
	var list []api.Approval
	h.call("GET", "/v1/approvals", reader, nil, &list)
	if len(list) != 0 {
		t.Fatalf("read sees %d approvals", len(list))
	}
	h.call("GET", "/v1/approvals", agent, nil, &list)
	if len(list) != 1 || list[0].Subject != "pr:7" {
		t.Fatalf("the agent's list: %+v", list)
	}
	h.call("GET", "/v1/approvals?state=decided", ops, nil, &list)
	if len(list) != 0 {
		t.Fatalf("decided: %+v", list)
	}

	// The file: inline, its own type, sandboxed; ranges for video seeks.
	resp, body := h.do("GET", "/v1/attachments/"+light.ID, ops, nil)
	hd := resp.Header
	if resp.StatusCode != 200 || hd.Get("Content-Type") != "image/png" || !strings.HasPrefix(hd.Get("Content-Disposition"), "inline") ||
		hd.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(hd.Get("Content-Security-Policy"), "sandbox") ||
		!bytes.Equal(body, pngOf(color.White)) {
		t.Fatalf("served: %d %v", resp.StatusCode, hd)
	}
	req, _ = http.NewRequest("GET", h.ts.URL+"/v1/attachments/"+light.ID, nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Range", "bytes=0-3")
	resp, body = h.send(req)
	if resp.StatusCode != http.StatusPartialContent || string(body) != "\x89PNG" {
		t.Fatalf("range: %d %q", resp.StatusCode, body)
	}
	h.fail("GET", "/v1/attachments/"+preview.ID, ops, nil, api.CodeNotFound)
	h.fail("GET", "/v1/attachments/nope", ops, nil, api.CodeNotFound)

	// The agent waits; the owner decides.
	waited := make(chan api.Approval, 1)
	go func() {
		var w api.Approval
		resp, data := h.do("GET", approvalPath("pr:7", "?wait_ms=20000"), agent, nil)
		if resp.StatusCode == 200 {
			json.Unmarshal(data, &w)
		}
		waited <- w
	}()
	time.Sleep(100 * time.Millisecond)
	h.fail("POST", approvalPath("pr:7", "/decide"), agent, api.DecideRequest{Decision: "approved"}, api.CodeForbidden)
	h.fail("POST", approvalPath("pr:7", "/decide"), ops, api.DecideRequest{Decision: "approved", Request: a.Request + 1}, api.CodeConflict)
	h.fail("POST", approvalPath("pr:7", "/decide"), ops, api.DecideRequest{Decision: "changes_requested"}, api.CodeBadRequest)
	var decided api.Approval
	h.call("POST", approvalPath("pr:7", "/decide"), ops, api.DecideRequest{Decision: "approved", Comment: "Ship it", Request: a.Request}, &decided)
	if decided.State != api.ApprovalApproved || decided.Decision.By != "owner" || decided.Decision.HeadSHA != sha {
		t.Fatalf("decided: %+v", decided)
	}
	select {
	case w := <-waited:
		if w.State != api.ApprovalApproved || w.Decision == nil || w.Decision.Comment != "Ship it" {
			t.Fatalf("the agent's wait: %+v", w)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's wait did not return")
	}

	// Events: requested, attachments, decided; no text in them, readable by read.
	var evs []api.Event
	h.call("GET", "/v1/events/list?types=approval.requested,approval.decided,attachment.added", reader, nil, &evs)
	if len(evs) != 5 || evs[4].Type != api.EvApprovalDecided || evs[4].Data["decision"] != "approved" {
		t.Fatalf("events: %+v", evs)
	}
	raw, _ := json.Marshal(evs)
	for _, text := range []string{"Dark mode", "Ship it", "Queue, light", "feat/dark", "preview.example.com"} {
		if bytes.Contains(raw, []byte(text)) {
			t.Errorf("events carry %q", text)
		}
	}

	// The decision is commented on the pull request, with the write token only.
	waitUntil(t, func() bool {
		var n int
		gh.Do(func(f *vcstest.Fake) { n = len(f.Comments) })
		return n == 1
	})
	gh.Do(func(f *vcstest.Fake) {
		c := f.Comments[0]
		if c.Number != 7 || c.Token != writeToken || !strings.Contains(c.Body, "**Approved** by owner") || !strings.Contains(c.Body, "> Ship it") {
			t.Errorf("comment: %+v", c)
		}
		for _, r := range f.Requests {
			if strings.Contains(r.Path, "/comments") && r.Status != 201 {
				t.Errorf("comment request: %+v", r)
			}
		}
	})

	// vcs.expose read: every read login sees it.
	h.applyVCS("read")
	h.call("GET", approvalPath("pr:7", ""), reader, nil, &a)
	if len(a.History) != 2 || a.Decision == nil {
		t.Fatalf("read with expose read: %+v", a)
	}
	if resp, _ := h.do("GET", "/v1/attachments/"+light.ID, reader, nil); resp.StatusCode != 200 {
		t.Fatalf("read with expose read: the file: %d", resp.StatusCode)
	}
}

// TestApprovalBranchSubject: a branch name with a slash survives the path (escaped), and a
// branch subject links to the branch on the host.
func TestApprovalBranchSubject(t *testing.T) {
	h, _ := newApprovalHarness(t, nil)
	agent := h.token("agent", "submit")
	var a api.Approval
	h.call("POST", approvalPath("branch:agent/fix-empty", "/request"), agent, api.ApprovalRequest{Summary: "s", Title: "Fix the empty state",
		HeadSHA: strings.Repeat("b", 40)}, &a)
	if a.Subject != "branch:agent/fix-empty" || a.Branch != "agent/fix-empty" || a.Title != "Fix the empty state" {
		t.Fatalf("branch: %+v", a)
	}
	h.call("GET", "/v1/projects/demo/approvals/branch:agent%2Ffix-empty", h.admin, nil, &a)
	if !strings.HasSuffix(a.URL, "/tree/agent%2Ffix-empty") {
		t.Fatalf("the branch's page: %+v", a)
	}
	h.fail("POST", approvalPath("branch:a..b", "/request"), agent, api.ApprovalRequest{Summary: "s"}, api.CodeBadRequest)
	h.fail("POST", approvalPath("issue:4", "/request"), agent, api.ApprovalRequest{Summary: "s"}, api.CodeBadRequest)
	h.fail("POST", "/v1/projects/nope/approvals/pr:1/request", agent, api.ApprovalRequest{Summary: "s"}, api.CodeUnknownProject)
}

// endless is a PNG header followed by zeros forever.
type endless struct {
	sent atomic.Int64
	head []byte
}

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, e.head)
	e.head = e.head[n:]
	for i := n; i < len(p); i++ {
		p[i] = 0
	}
	e.sent.Add(int64(len(p)))
	return len(p), nil
}

// TestApprovalUploadLimits: attachment_max refuses before the body is read (Content-Length) or
// once the limit is passed (chunked, never the whole body); the project's cap refuses rather
// than evicting; uploads are rate-limited per token.
func TestApprovalUploadLimits(t *testing.T) {
	h, _ := newApprovalHarness(t, func(s *Server) { s.attachBuckets = newBuckets(6, time.Hour, 16) })
	agent := h.token("agent", "submit")
	h.call("PUT", "/v1/settings", h.admin, api.Settings{AttachmentMax: "600KiB", AttachmentsProjectMax: "1MiB"}, &api.Settings{})

	big := append(pngOf(color.White), make([]byte, 700<<10)...)
	resp, data := h.upload(agent, "pr:1", nil, bytes.NewReader(big)) // 1: Content-Length over the limit
	h.wantError("over attachment_max", resp, data, api.CodeTooLarge)

	// 2: chunked, endless: refused once past the limit, without reading it all.
	pr, pw := io.Pipe()
	src := &endless{head: pngOf(color.White)}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, err := io.Copy(pw, io.LimitReader(src, 64<<20))
		pw.CloseWithError(err)
	}()
	req, _ := http.NewRequest("POST", h.ts.URL+approvalPath("pr:1", "/attachments"), pr)
	req.Header.Set("Authorization", "Bearer "+agent)
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		h.wantError("chunked over attachment_max", res, b, api.CodeTooLarge)
	}
	pr.CloseWithError(io.ErrClosedPipe)
	<-copied
	if n := src.sent.Load(); n >= 64<<20 {
		t.Fatalf("the server read the whole body (%d bytes)", n)
	}

	mid := append(pngOf(color.White), make([]byte, 400<<10)...)
	h.attach(agent, "pr:1", url.Values{"variant": {"light"}}, mid)                              // 3
	h.attach(agent, "pr:1", url.Values{"variant": {"dark"}}, mid)                               // 4
	resp, data = h.upload(agent, "pr:2", url.Values{"variant": {"dark"}}, bytes.NewReader(mid)) // 5: over the project's cap
	h.wantError("over attachments_project_max", resp, data, api.CodeTooLarge)
	h.attach(agent, "pr:1", url.Values{"variant": {"dark"}}, pngOf(color.Black)) // 6: replaces a 400 KiB one
	resp, data = h.upload(agent, "pr:1", nil, bytes.NewReader(pngOf(color.Black)))
	h.wantError("rate limit", resp, data, api.CodeBusy)
	// The replaced file is gone from the disk; the two stored remain.
	files, _ := filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(files) != 2 {
		t.Fatalf("files on disk: %v", files)
	}
}

// TestApprovalLabelRequest: a pull request that gets the project's approval label is asked
// about at the next sync, with its title as the summary.
func TestApprovalLabelRequest(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	ops := h.token("owner", "operate")
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 9, Title: "feat: settings page", Author: "dev-a", HeadRef: "feat/settings", HeadSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Labels: []string{"needs-owner-ui"}, Updated: time.Now()},
			{Number: 8, Title: "fix: typo", Author: "dev-b", HeadRef: "fix/typo", HeadSHA: strings.Repeat("d", 40), BaseRef: "main", State: "open", Updated: time.Now()},
		}
	})
	p, _ := h.srv.store.Project(context.Background(), api.DefaultOrg, "demo")
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	var list []api.Approval
	h.call("GET", "/v1/approvals?project=demo", ops, nil, &list)
	if len(list) != 1 || list[0].Subject != "pr:9" || list[0].Summary != "feat: settings page" || list[0].RequestedBy != "vcs:needs-owner-ui" {
		t.Fatalf("label: %+v", list)
	}
	// An agent below vcs.expose may join an approval only the label asked for, and sees nothing
	// of the host's: no title, no summary (the PR's title).
	agent := h.token("agent", "submit")
	h.attach(agent, "pr:9", url.Values{"variant": {"light"}}, pngOf(color.White))
	var mine api.Approval
	h.call("GET", approvalPath("pr:9", ""), agent, nil, &mine)
	if mine.Title != "" || mine.Summary != "" || mine.History[0].Summary != "" || mine.Branch != "" || len(mine.Attachments) != 1 {
		t.Fatalf("the agent's view of a labelled PR: %+v", mine)
	}
	// Requesting an approval of a synced PR nobody asked about tells it nothing of the PR.
	var probe api.Approval
	h.call("POST", approvalPath("pr:8", "/request"), agent, api.ApprovalRequest{Summary: "probe"}, &probe)
	if probe.Title != "" || probe.Branch != "" || probe.URL != "" || probe.HeadSHA != "" || probe.PRState != "" {
		t.Fatalf("a probe learns the PR: %+v", probe)
	}
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	var a api.Approval
	h.call("GET", approvalPath("pr:9", ""), ops, nil, &a)
	if len(a.History) != 1 {
		t.Fatalf("asked again at the next sync: %+v", a.History)
	}
}

// TestApprovalRetention: the hourly pass deletes old decided approvals with their files, and
// files no row names.
func TestApprovalRetention(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	h := newHarnessSetup(t, Options{Now: clock}, nil)
	h.applyVCS("operate")
	agent := h.token("agent", "submit")
	ops := h.token("owner", "operate")
	at := h.attach(agent, "pr:3", nil, pngOf(color.White))
	h.call("POST", approvalPath("pr:3", "/request"), agent, api.ApprovalRequest{Summary: "s"}, &api.Approval{})
	h.call("POST", approvalPath("pr:3", "/decide"), ops, api.DecideRequest{Decision: "approved"}, &api.Approval{})
	file := h.srv.attachmentFile(api.DefaultOrg, mustAttachment(t, h, at.ID))
	stray := filepath.Join(filepath.Dir(file), "stray.png")
	os.WriteFile(stray, []byte("x"), 0o640)
	old := now.Add(-7 * time.Hour)
	os.Chtimes(stray, old, old)

	h.srv.retain(context.Background(), now.Add(15*24*time.Hour))
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the decided approval's file stayed: %v", err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("a file no row names stayed: %v", err)
	}
	h.fail("GET", approvalPath("pr:3", ""), ops, nil, api.CodeNotFound)
}

func mustAttachment(t *testing.T, h *harness, id string) api.Attachment {
	t.Helper()
	a, err := h.srv.store.AttachmentByID(context.Background(), api.DefaultOrg, id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSniffAttachment(t *testing.T) {
	for in, want := range map[string]string{
		"\x89PNG\r\n\x1a\n....":                                "image/png",
		"\xff\xd8\xff\xe0....":                                 "image/jpeg",
		"GIF89a..":                                             "image/gif",
		"RIFF\x00\x00\x00\x00WEBPVP8 ":                         "image/webp",
		"\x00\x00\x00\x20ftypisom\x00\x00\x02\x00":             "video/mp4",
		"\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01\x42\x82\x84webm": "video/webm",
		"\x00\x00\x00\x18ftypqt  ":                             "",
		"<?xml version=\"1.0\"?><svg/>":                        "",
		"%PDF-1.7":                                             "",
		"":                                                     "",
	} {
		if got, _, _ := sniffAttachment([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
