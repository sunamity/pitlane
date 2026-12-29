package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/proxyauth/accesstest"
	"github.com/sunamity/pitlane/internal/store"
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

// decide posts a decision through a web session and returns the response.
func (b *browser) decide(subject string, d api.DecideRequest) (*http.Response, []byte) {
	return b.write("POST", approvalPath(subject, "/decide"), d)
}

// TestApprovals: an agent (here with an operate token) attaches screenshots and a preview link
// and asks for approval; read logins below vcs.expose see nothing; no bearer token decides, nor
// the requester's own session; the owner decides in a web session the request and head it saw;
// the agent's long poll returns the decision; the decision is commented on the pull request
// with the write token.
func TestApprovals(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	reader := h.token("viewer", "read")
	agent := h.token("agent", "operate")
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
	// Metadata after the file is refused: the file was checked without it.
	mp.Reset()
	mw = multipart.NewWriter(&mp)
	fw, _ = mw.CreateFormFile("file", "late.png")
	fw.Write(pngOf(color.Black))
	mw.WriteField("variant", "dark")
	mw.Close()
	req, _ = http.NewRequest("POST", h.ts.URL+approvalPath("pr:7", "/attachments"), &mp)
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, data = h.send(req)
	h.wantError("a field after the file", resp, data, api.CodeBadRequest)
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
	if a.State != api.ApprovalPending || a.PR != 7 || a.Title != "feat: dark mode" || a.Branch != "feat/dark" || a.HeadSHA != sha ||
		a.RequestSHA != sha || len(a.Attachments) != 3 || a.Agent == nil || a.Agent.Agent != "coder" || a.Notice == "" {
		t.Fatalf("requested: %+v", a)
	}
	var full api.Approval
	h.call("GET", approvalPath("pr:7", ""), ops, nil, &full)
	if full.Title != "feat: dark mode" || full.Branch != "feat/dark" || full.HeadSHA != sha || !strings.Contains(full.URL, "/pull/7") {
		t.Fatalf("the owner's view: %+v", full)
	}

	// Below vcs.expose (operate), neither the reader nor the stranger sees it.
	h.fail("GET", approvalPath("pr:7", ""), reader, nil, api.CodeForbidden)
	h.fail("GET", approvalPath("pr:7", ""), stranger, nil, api.CodeForbidden)
	// Below vcs.expose, no pull request subjects at all.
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
		!strings.Contains(hd.Get("Cache-Control"), "no-cache") || hd.Get("ETag") == "" ||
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
		resp, data := h.do("GET", approvalPath("pr:7", "?wait_ms=20000&round=1"), agent, nil) // its round: new evidence in it does not end the wait
		if resp.StatusCode == 200 {
			json.Unmarshal(data, &w)
		}
		waited <- w
	}()
	time.Sleep(100 * time.Millisecond)
	seen := api.DecideRequest{Decision: "approved", Comment: "Ship it, @dev-a", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}
	// No bearer token decides, whatever its scope: an agent may hold one.
	for _, tok := range []string{agent, ops, h.admin} {
		h.fail("POST", approvalPath("pr:7", "/decide"), tok, seen, api.CodePersonRequired)
	}
	// Nor the requester in a web session of its own.
	resp, data = h.login(agent).decide("pr:7", seen)
	h.wantError("self-approval", resp, data, api.CodeForbidden)
	owner := h.login(ops)
	for _, c := range []struct {
		d    api.DecideRequest
		code string
	}{
		{api.DecideRequest{Decision: "approved", Request: a.Request + 1, Evidence: a.Evidence, HeadSHA: sha}, api.CodeConflict},                 // another request
		{api.DecideRequest{Decision: "approved", Request: a.Request, Evidence: a.Evidence, HeadSHA: strings.Repeat("b", 40)}, api.CodeConflict}, // another head
		{api.DecideRequest{Decision: "approved", Evidence: a.Evidence, HeadSHA: sha}, api.CodeBadRequest},                                       // no request
		{api.DecideRequest{Decision: "changes_requested", Request: a.Request, Evidence: a.Evidence, HeadSHA: sha}, api.CodeBadRequest},          // no comment
	} {
		resp, data := owner.decide("pr:7", c.d)
		h.wantError(fmt.Sprintf("%+v", c.d), resp, data, c.code)
	}
	// Evidence that changes after the owner looked: the decision is refused, then made again.
	h.attach(agent, "pr:7", url.Values{"caption": {"one more"}}, pngOf(color.Gray{Y: 128}))
	resp, data = owner.decide("pr:7", seen)
	h.wantError("changed evidence", resp, data, api.CodeConflict)
	h.call("GET", approvalPath("pr:7", ""), ops, nil, &a)
	seen.Evidence = a.Evidence
	resp, data = owner.decide("pr:7", seen)
	var decided api.Approval
	if json.Unmarshal(data, &decided); resp.StatusCode != 200 || decided.State != api.ApprovalApproved || decided.Decision.By != "owner" || decided.Decision.HeadSHA != sha {
		t.Fatalf("decided: %d %s", resp.StatusCode, data)
	}
	select {
	case w := <-waited:
		if w.State != api.ApprovalApproved || w.Decision == nil || w.Decision.Comment != "Ship it, @dev-a" {
			t.Fatalf("the agent's wait: %+v", w)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's wait did not return")
	}

	// Events: requested, attachments, decided; no text in them, readable by read.
	var evs []api.Event
	h.call("GET", "/v1/events/list?types=approval.requested,approval.decided,attachment.added", reader, nil, &evs)
	if len(evs) != 6 || evs[5].Type != api.EvApprovalDecided || evs[5].Data["decision"] != "approved" {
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
		// Not the decider's name (an email, maybe), and the quoted comment mentions nobody.
		if c.Number != 7 || c.Token != writeToken || !strings.Contains(c.Body, "**Approved** by the owner") || !strings.Contains(c.Body, "> Ship it, &#64;dev-a") ||
			strings.Contains(c.Body, "@") {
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
	agent := h.token("agent", "operate")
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
	h.attach(agent, "pr:1", url.Values{"variant": {"dark"}}, pngOf(color.Black)) // 6: kept beside the 400 KiB dark one
	resp, data = h.upload(agent, "pr:1", nil, bytes.NewReader(pngOf(color.Black)))
	h.wantError("rate limit", resp, data, api.CodeBusy)
	// Every stored upload keeps its file.
	files, _ := filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(files) != 3 {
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
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	var a api.Approval
	h.call("GET", approvalPath("pr:9", ""), ops, nil, &a)
	if len(a.History) != 1 {
		t.Fatalf("asked again at the next sync: %+v", a.History)
	}
}

// TestApprovalBelowExpose: a token below the project's vcs.expose asks for approval of a branch
// only, naming its commit, and sees nothing synced from the host: not the branch's pull request,
// its head or whether it moved; it never joins another token's approval.
func TestApprovalBelowExpose(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	agent := h.token("agent", "submit")
	stranger := h.token("stranger", "submit")
	ops := h.token("owner", "operate")
	prHead, mine := strings.Repeat("c", 40), strings.Repeat("e", 40)
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 12, Title: "fix: empty state", Author: "dev-a", HeadRef: "agent/fix", HeadSHA: prHead, BaseRef: "main", State: "open", Updated: time.Now()}}
	})
	p, _ := h.srv.store.Project(context.Background(), api.DefaultOrg, "demo")
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// No pull request subjects: probing one would reveal it.
	resp, data := h.upload(agent, "pr:12", nil, bytes.NewReader(pngOf(color.White)))
	h.wantError("attach to a PR", resp, data, api.CodeForbidden)
	h.fail("POST", approvalPath("pr:12", "/request"), agent, api.ApprovalRequest{Summary: "probe", HeadSHA: mine}, api.CodeForbidden)
	// A branch, with the commit the evidence shows.
	h.attach(agent, "branch:agent/fix", url.Values{"variant": {"dark"}}, pngOf(color.Black))
	h.fail("POST", approvalPath("branch:agent/fix", "/request"), agent, api.ApprovalRequest{Summary: "s"}, api.CodeBadRequest)
	var a api.Approval
	h.call("POST", approvalPath("branch:agent/fix", "/request"), agent, api.ApprovalRequest{Summary: "s", Title: "Fix the empty state", HeadSHA: mine}, &a)
	if a.PR != 0 || a.Title != "Fix the empty state" || a.URL != "" || a.HeadSHA != "" || a.Stale || a.RequestSHA != mine || a.History[0].HeadSHA != mine {
		t.Fatalf("the agent's view: %+v", a)
	}
	// The owner sees the branch's pull request, its head, and that it is not the request's.
	var full api.Approval
	h.call("GET", approvalPath("branch:agent/fix", ""), ops, nil, &full)
	if full.PR != 12 || full.Title != "fix: empty state" || full.HeadSHA != prHead || !full.Stale {
		t.Fatalf("the owner's view: %+v", full)
	}
	resp, data = h.login(ops).decide("branch:agent/fix", api.DecideRequest{Decision: "approved", Request: full.Request, Evidence: full.Evidence, HeadSHA: full.HeadSHA})
	wantStatus(t, resp, data, 200)
	h.call("GET", approvalPath("branch:agent/fix", ""), agent, nil, &a)
	if a.State != api.ApprovalApproved || a.Decision.HeadSHA != mine || a.Stale || a.HeadSHA != "" || a.History[1].HeadSHA != mine {
		t.Fatalf("the agent's view of the decision: %+v", a)
	}
	// Another token below vcs.expose may not join it.
	resp, data = h.upload(stranger, "branch:agent/fix", url.Values{"url": {"https://preview.example.com/x"}}, nil)
	h.wantError("a stranger joins", resp, data, api.CodeForbidden)
	h.fail("GET", approvalPath("branch:agent/fix", ""), stranger, nil, api.CodeForbidden)
}

// TestApprovalRetention: the hourly pass deletes old decided approvals with their files, and
// files no row names.
func TestApprovalRetention(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	h := newHarnessSetup(t, Options{Now: clock}, nil)
	h.applyVCS("operate")
	agent := h.token("agent", "operate")
	ops := h.token("owner", "operate")
	at := h.attach(agent, "pr:3", nil, pngOf(color.White))
	var a api.Approval
	h.call("POST", approvalPath("pr:3", "/request"), agent, api.ApprovalRequest{Summary: "s"}, &a)
	resp, data := h.login(ops).decide("pr:3", api.DecideRequest{Decision: "approved", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA})
	wantStatus(t, resp, data, 200)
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

// TestApprovalDecideWithAccess: where Cloudflare Access logs people in, only a person's Access
// identity decides: a token-login session is refused (person_required), on either listener; the
// UI is told which logins may (session.get people). Without Access, any session may, and doctor
// says so.
func TestApprovalDecideWithAccess(t *testing.T) {
	h, iss, uiURL := accessHarness(t)
	h.applyVCS("operate")
	agent := h.token("agent", "operate")
	ops := h.token("owner", "operate")
	var a api.Approval
	h.call("POST", approvalPath("branch:agent/x", "/request"), agent, api.ApprovalRequest{Summary: "s", HeadSHA: strings.Repeat("a", 40)}, &a)
	seen := api.DecideRequest{Decision: "approved", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}

	// A token-login session: refused for deciding, on the main listener and on ui_listen, and
	// told so in session.get; it works for everything else.
	owner := h.login(ops)
	resp, data := owner.decide("branch:agent/x", seen)
	e := h.wantError("a token session decides", resp, data, api.CodePersonRequired)
	if !strings.Contains(e.Next, "Cloudflare Access") {
		t.Errorf("next: %q", e.Next)
	}
	onUI := &browser{h: h, base: uiURL, cookie: owner.cookie, name: owner.name, csrf: owner.csrf}
	resp, data = onUI.decide("branch:agent/x", seen)
	h.wantError("a token session on ui_listen", resp, data, api.CodePersonRequired)
	resp, data = owner.do("GET", "/v1/session", nil, nil)
	var info api.SessionInfo
	if json.Unmarshal(data, &info); resp.StatusCode != 200 || info.People || info.DecideHint != e.Next {
		t.Fatalf("a token session's session.get: %d %s", resp.StatusCode, data)
	}
	resp, data = owner.do("GET", approvalPath("branch:agent/x", ""), nil, nil)
	wantStatus(t, resp, data, 200)

	// A person through Access (operate): may decide.
	alice := accessBrowser(h, uiURL, accessSign(iss, "alice@example.com"))
	resp, data = alice.do("GET", "/v1/session", nil, nil)
	if info = (api.SessionInfo{}); json.Unmarshal(data, &info) != nil || resp.StatusCode != 200 || !info.People || info.DecideHint != "" {
		t.Fatalf("an Access identity's session.get: %d %s", resp.StatusCode, data)
	}
	alice.csrf = info.CSRF
	resp, data = alice.decide("branch:agent/x", seen)
	var decided api.Approval
	if json.Unmarshal(data, &decided); resp.StatusCode != 200 || decided.Decision == nil || decided.Decision.By != "alice@example.com" {
		t.Fatalf("Access decides: %d %s", resp.StatusCode, data)
	}

	// Doctor: no warning with Access; one without it.
	warning := func(h *harness) bool {
		var d api.Doctor
		h.call("GET", "/v1/doctor", h.admin, nil, &d)
		return slices.ContainsFunc(d.Checks, func(c api.Check) bool {
			return c.Name == "approvals" && c.OK && c.Warn && strings.Contains(c.Detail, "token-login sessions") && strings.Contains(c.Next, "Cloudflare Access")
		})
	}
	plain := newHarness(t)
	if warning(h) || !warning(plain) {
		t.Errorf("the approvals warning: with Access %v, without %v", warning(h), warning(plain))
	}
	resp, data = plain.login(plain.admin).do("GET", "/v1/session", nil, nil)
	if json.Unmarshal(data, &info); !info.People {
		t.Errorf("without Access a token session may decide: %s", data)
	}
}

// With apply_on_main, a person may decide on the main listener too, by their Access identity
// alone; a token session the same browser holds wins there, as for everything on that
// listener, and is refused, as session.get says.
func TestApprovalDecideAccessOnMain(t *testing.T) {
	h, iss, _ := accessHarness(t, func(c *proxyauth.CloudflareAccessConfig) { c.ApplyOnMain = true })
	h.applyVCS("operate")
	agent := h.token("agent", "operate")
	var a api.Approval
	h.call("POST", approvalPath("branch:agent/x", "/request"), agent, api.ApprovalRequest{Summary: "s", HeadSHA: strings.Repeat("a", 40)}, &a)
	d := api.DecideRequest{Decision: "approved", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}

	both := accessBrowser(h, h.ts.URL, accessSign(iss, "alice@example.com"))
	tokenSession := h.login(h.admin)
	both.cookie, both.csrf = tokenSession.cookie, tokenSession.csrf
	resp, data := both.do("GET", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 200, `"user":"admin"`, `"decide_hint"`)
	resp, data = both.decide("branch:agent/x", d)
	h.wantError("a token session on main", resp, data, api.CodePersonRequired)

	alice := accessBrowser(h, h.ts.URL, accessSign(iss, "alice@example.com"))
	alice.csrf = h.srv.proxyCSRF("alice@example.com")
	resp, data = alice.decide("branch:agent/x", d)
	wantStatus(t, resp, data, 200, `"by":"alice@example.com"`)
}

// accessSign is a valid Access assertion for email.
func accessSign(iss *accesstest.Issuer, email string) string {
	return iss.Sign(accesstest.Claims{Email: email, Aud: accessAud, IssuedAt: time.Now()})
}

// TestAttachmentsKeptAndDeleted: uploads with the same metadata are all kept; a submit token
// deletes its own from a round not yet decided, never another's, and not once the round is
// decided; operate deletes any. Every deletion removes the file and is recorded.
func TestAttachmentsKeptAndDeleted(t *testing.T) {
	h, _ := newApprovalHarness(t, nil)
	h.applyVCS("read")
	agent := h.token("agent", "submit")
	other := h.token("other-agent", "submit")
	ops := h.token("owner", "operate")
	const subject = "branch:agent/fix"
	same := url.Values{"caption": {"Queue"}}
	a := h.attach(agent, subject, same, pngOf(color.White))
	b := h.attach(agent, subject, same, pngOf(color.Black))
	c := h.attach(agent, subject, nil, pngOf(color.Gray{Y: 128}))
	var ap api.Approval
	h.call("GET", approvalPath(subject, ""), agent, nil, &ap)
	if len(ap.Attachments) != 3 || ap.Attachments[0].ID != a.ID || ap.Attachments[1].ID != b.ID || ap.Attachments[2].ID != c.ID {
		t.Fatalf("attachments: %+v", ap.Attachments)
	}

	h.fail("DELETE", "/v1/attachments/"+a.ID, other, nil, api.CodeForbidden)
	file := h.srv.attachmentFile(api.DefaultOrg, a)
	var gone api.Attachment
	h.call("DELETE", "/v1/attachments/"+a.ID, agent, nil, &gone)
	if gone.ID != a.ID {
		t.Fatalf("deleted: %+v", gone)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the file stays: %v", err)
	}
	h.fail("DELETE", "/v1/attachments/"+a.ID, agent, nil, api.CodeNotFound)

	// Decided: the round is a record; only operate deletes from it.
	ctx := context.Background()
	r, err := h.srv.store.RequestApproval(ctx, api.DefaultOrg, store.ApprovalInput{Project: "demo", Subject: subject, Summary: "s", Actor: "agent", HeadSHA: strings.Repeat("b", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.store.DecideApproval(ctx, api.DefaultOrg, "demo", subject, api.DecideRequest{Decision: api.ApprovalApproved, Request: r.Request, Evidence: r.Evidence, HeadSHA: r.HeadSHA}, store.AttachLimits{}, "owner"); err != nil {
		t.Fatal(err)
	}
	h.fail("DELETE", "/v1/attachments/"+b.ID, agent, nil, api.CodeConflict)
	h.call("DELETE", "/v1/attachments/"+b.ID, ops, nil, &gone)

	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+api.EvAttachmentDeleted, h.admin, nil, &evs)
	if len(evs) != 2 || evs[0].Actor != "agent" || evs[1].Actor != "owner" || evs[1].Data["uploaded_by"] != "agent" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestApprovalWithdraw(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	h.applyVCS("read")
	agent, other, operator := h.token("agent", "submit"), h.token("other", "submit"), h.token("ops", "operate")
	request, withdraw := approvalPath("pr:7", "/request"), approvalPath("pr:7", "/withdraw")
	h.call("POST", request, agent, api.ApprovalRequest{Summary: "review"}, &api.Approval{})
	h.fail("POST", withdraw, other, nil, api.CodeForbidden)
	h.fail("POST", withdraw, operator, nil, api.CodeForbidden)
	var draft api.Approval
	h.call("POST", withdraw, agent, api.WithdrawRequest{Reason: "too early"}, &draft)
	if draft.State != api.ApprovalDraft || len(draft.History) != 2 || draft.History[1].By != "agent" || draft.History[1].Reason != "too early" {
		t.Fatalf("requester withdrawal: %+v", draft)
	}
	h.call("POST", request, agent, api.ApprovalRequest{Summary: "try again"}, &api.Approval{})
	h.call("POST", withdraw, h.admin, nil, &draft)
	if draft.State != api.ApprovalDraft || len(draft.History) != 4 || draft.History[3].By != "admin" || draft.Decision != nil {
		t.Fatalf("admin withdrawal: %+v", draft)
	}
	gh.Do(func(f *vcstest.Fake) {
		if len(f.Comments) != 0 {
			t.Errorf("withdrawal posted a comment: %+v", f.Comments)
		}
	})
}

func TestPendingApprovalFilter(t *testing.T) {
	h, _ := newApprovalHarness(t, nil)
	agent := h.token("agent", "submit")
	for _, sub := range []string{"branch:current", "branch:old"} {
		h.call("POST", approvalPath(sub, "/request"), agent, api.ApprovalRequest{Summary: "review", HeadSHA: strings.Repeat("a", 40)}, &api.Approval{})
	}
	err := h.srv.store.PutWork(context.Background(), api.DefaultOrg, "demo", "example-org/app", store.WorkUpdate{PRs: []api.PullRequest{{Number: 7, State: api.PROpen, HeadRef: "old", HeadSHA: strings.Repeat("b", 40)}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, query string
		want         []string
	}{
		{h.admin, "", []string{"branch:current"}},
		{h.admin, "?state=pending&limit=1", []string{"branch:current"}},
		{h.admin, "?state=stale", []string{"branch:old"}},
		{h.admin, "?state=all", []string{"branch:current", "branch:old"}},
		{agent, "?state=pending", []string{"branch:current", "branch:old"}},
		{agent, "?state=stale", nil},
	} {
		var list []api.Approval
		h.call("GET", "/v1/approvals"+tc.query, tc.token, nil, &list)
		var got []string
		for _, a := range list {
			got = append(got, a.Subject)
			if a.Stale != (tc.token == h.admin && a.Subject == "branch:old") {
				t.Errorf("%s unexpected stale: %+v", tc.query, a)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.query, got, tc.want)
		}
	}

	// A page at a time, after the last one listed: each once, in the order of the whole list.
	var all, paged []string
	var list []api.Approval
	h.call("GET", "/v1/approvals?state=all", h.admin, nil, &list)
	for _, a := range list {
		all = append(all, a.ID)
	}
	for before := ""; len(paged) <= len(all); before = paged[len(paged)-1] {
		var page []api.Approval
		h.call("GET", "/v1/approvals?state=all&limit=1&before="+before, h.admin, nil, &page)
		if len(page) == 0 {
			break
		}
		paged = append(paged, page[0].ID)
	}
	if len(all) != 2 || !slices.Equal(all, paged) {
		t.Errorf("paged %v, want %v", paged, all)
	}
	h.fail("GET", "/v1/approvals?state=all&before=nope", h.admin, nil, api.CodeNotFound)
}
