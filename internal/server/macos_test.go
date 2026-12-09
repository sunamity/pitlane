package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

// The macOS menu bar app (macos/) reads this server's API. Its unit tests decode fixtures of
// real answers, which TestMacOSFixtures writes with PITLANE_UPDATE_MACOS_FIXTURES=1:
//
//	PITLANE_UPDATE_MACOS_FIXTURES=1 go test ./internal/server -run TestMacOSFixtures
//
// Without it, the test checks that every key of the committed fixtures is still in the
// server's answers, so a renamed or dropped field fails here, next to the change, and not
// only in the app's tests on a Mac.
const macosFixtures = "../../macos/Tests/PitlaneCoreTests/Fixtures"

// fixtureVolatile are keys whose presence depends on timing (the scheduler's estimates, the
// machine's long poll, host samples), not on the API's shape.
var fixtureVolatile = []string{"wait_reason", "estimated_start", "estimated_machine", "sched_cost", "estimate", "waiting", "host", "phase", "usage", "image"}

func TestMacOSFixtures(t *testing.T) {
	h, gh := newWorkHarness(t)
	dev := h.token("dev-laptop", "submit")
	app := h.token("menubar", "operate")
	reader := h.token("viewer", "read")
	coder := h.token("coder-agent", "operate") // asks for approval of pull requests (vcs.expose operate)
	machine, mtok := h.joinMachine("studio-mac")

	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD"), &api.UploadResult{})
	agent := map[string]string{"agent": "coder", "session": "s-1", "session_title": "Login form", "model": "a-model"}
	never := ""
	submit := func(title string) api.Job {
		var sub api.SubmitResult
		h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1, Branch: "feature/login",
			Repo: "github.com/example-org/app", Title: title, Labels: agent, DedupeKey: &never}, &sub)
		return sub.Job
	}
	lease := func(want string) api.Lease {
		var l api.Lease
		h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, WaitMs: 5000, Running: []string{}}, &l)
		if l.JobID != want {
			t.Fatalf("lease: %+v, want job %s", l, want)
		}
		return l
	}
	report := func(l api.Lease, state string, exit int) {
		h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: state, ExitCode: &exit}, nil)
	}
	failed := submit("Unit tests for the login form")
	report(lease(failed.ID), api.StateFailed, 1)
	passed := submit("Unit tests, again")
	report(lease(passed.ID), api.StatePassed, 0)
	running := submit("Unit tests, the third time")
	l := lease(running.ID)
	h.call("POST", "/v1/jobs/"+running.ID+"/attempt/log?lease="+l.LeaseID+"&offset=0", mtok, []byte("running\n"), &api.LogReply{})
	queued := submit("Waiting its turn")

	// A pull request, merged and released, and an open one.
	now := time.Now().UTC()
	merged := now.Add(-time.Hour)
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 7, Title: "feat: login form", Author: "dev-a", HeadRef: "feature/login", HeadSHA: c1, BaseRef: "main", State: "open", Updated: now},
			{Number: 6, Title: "fix: empty list", Author: "dev-b", HeadRef: "fix/empty", HeadSHA: strings.Repeat("e", 40), BaseRef: "main", State: "closed",
				Updated: merged, Closed: &merged, Merged: &merged, MergeSHA: strings.Repeat("f", 40)},
		}
		f.Tags = []string{"v0.3.0"}
		f.Compares["v0.3.0...main"] = vcstest.Compare{Status: "ahead", Commits: []vcstest.Commit{{SHA: strings.Repeat("f", 40), Message: "fix: empty list (#6)"}}}
		f.Compares["v0.3.0..."+strings.Repeat("f", 40)] = vcstest.Compare{Status: "ahead"}
	})
	var work api.Work
	waitUntil(t, func() bool {
		h.call("GET", "/v1/work?project=demo", app, nil, &work)
		_, open := workItem(work, "pr:7")
		_, done := workItem(work, "pr:6")
		return open && done
	})

	var approval api.Approval
	h.call("POST", approvalPath("pr:7", "/request"), coder, api.ApprovalRequest{Summary: "The login form, light and dark.", Labels: agent}, &approval)
	h.call("POST", "/v1/machines/"+machine+"/pause", app, nil, &api.Machine{})
	h.call("POST", "/v1/machines/"+machine+"/resume", app, nil, &api.Machine{})
	var cancel api.CancelResult
	h.call("POST", "/v1/jobs/"+queued.ID+"/cancel", app, api.CancelRequest{Reason: "cancelled from the Pitlane menu bar app"}, &cancel)
	queued2 := submit("Queued behind the others")
	_ = queued2

	files := map[string][]byte{}
	get := func(name, path, token string) {
		resp, data := h.do("GET", path, token, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, data)
		}
		files[name] = data
	}
	get("me.json", "/v1/me", app)
	get("jobs.json", "/v1/jobs?limit=50", app)
	get("job.json", "/v1/jobs/"+failed.ID, app)
	get("machines.json", "/v1/machines", app)
	get("approvals.json", "/v1/approvals", app)
	get("projects.json", "/v1/projects", app)
	get("work.json", "/v1/work?project=demo", app)
	get("events.json", "/v1/events/list?limit=200", app)
	get("events-newest.json", "/v1/events/list?newest=true&limit=1", app)
	files["cancel.json"], _ = json.Marshal(cancel)
	_, files["error-forbidden.json"] = h.do("POST", "/v1/machines/"+machine+"/pause", reader, nil)

	// The web session the app opens to decide: no Origin, no Sec-Fetch-Site (not a browser).
	session := appSession(t, h, app)
	files["session.json"] = session.info

	// The event stream as the app follows it.
	types := "job.queued,job.started,job.finished,approval.requested,machine.state"
	var evs []api.Event
	h.call("GET", "/v1/events/list?limit=200&types="+types, app, nil, &evs)
	files["events.sse"] = readSSE(t, h, app, "?since=0&types="+types, len(evs))

	if os.Getenv("PITLANE_UPDATE_MACOS_FIXTURES") == "1" {
		if err := os.MkdirAll(macosFixtures, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, data := range files {
			if strings.HasSuffix(name, ".json") {
				var v any
				json.Unmarshal(data, &v)
				data, _ = json.MarshalIndent(v, "", "  ")
				data = append(data, '\n')
			}
			if err := os.WriteFile(filepath.Join(macosFixtures, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("wrote %d fixtures to %s", len(files), macosFixtures)
		return
	}
	for name, fresh := range files {
		committed, err := os.ReadFile(filepath.Join(macosFixtures, name))
		if err != nil {
			t.Errorf("%s: %v (PITLANE_UPDATE_MACOS_FIXTURES=1 writes it)", name, err)
			continue
		}
		if strings.HasSuffix(name, ".sse") {
			if a, b := sseTypes(committed), sseTypes(fresh); !slices.Equal(a, b) {
				t.Errorf("%s: event types %v, the server now sends %v (PITLANE_UPDATE_MACOS_FIXTURES=1 updates it)", name, a, b)
			}
			continue
		}
		have := keyPaths(t, fresh)
		for _, p := range keyPaths(t, committed) {
			if !slices.Contains(have, p) && !volatileKey(p) {
				t.Errorf("%s: the server no longer sends %s, which the macOS app's fixture has: update the app (macos/Sources/PitlaneCore) and the fixtures (PITLANE_UPDATE_MACOS_FIXTURES=1)", name, p)
			}
		}
	}
}

func volatileKey(path string) bool {
	for _, k := range fixtureVolatile {
		if strings.HasSuffix(path, "."+k) || strings.Contains(path, "."+k+".") {
			return true
		}
	}
	return false
}

// keyPaths lists the key paths of a JSON document: ".jobs[].labels" style, arrays merged; the
// keys of free-form maps (labels, data, env) are not part of the shape.
func keyPaths(t *testing.T, data []byte) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, data)
	}
	set := map[string]bool{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				p := prefix + "." + k
				set[p] = true
				switch k {
				case "labels", "data", "env", "spec", "outputs", "limits", "counts", "finished":
					continue
				}
				walk(p, val)
			}
		case []any:
			for _, e := range x {
				walk(prefix+"[]", e)
			}
		}
	}
	walk("", v)
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func sseTypes(stream []byte) []string {
	var out []string
	for _, line := range strings.Split(string(stream), "\n") {
		if t, ok := strings.CutPrefix(line, "event: "); ok {
			out = append(out, t)
		}
	}
	return out
}

// readSSE reads n events of the stream as raw bytes.
func readSSE(t *testing.T, h *harness, token, query string, n int) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/v1/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	r := bufio.NewReader(resp.Body)
	for got := 0; got < n; {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("after %d of %d events: %v", got, n, err)
		}
		out.WriteString(line)
		if line == "\n" {
			got++
		}
	}
	return out.Bytes()
}

type appWebSession struct {
	cookie *http.Cookie
	csrf   string
	info   []byte // session.get's answer
}

// appSession opens a web session the way the menu bar app does: POST /v1/session with the
// token in the body, no Authorization, no Origin or Sec-Fetch-Site; then GET /v1/session.
func appSession(t *testing.T, h *harness, token string) appWebSession {
	t.Helper()
	body, _ := json.Marshal(api.LoginRequest{Token: token})
	resp, err := http.Post(h.ts.URL+"/v1/session", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("session.create: %d %s", resp.StatusCode, data)
	}
	var s appWebSession
	for _, c := range resp.Cookies() {
		if c.Name == api.SessionCookie || c.Name == api.SecureSessionCookie {
			s.cookie = c
		}
	}
	if s.cookie == nil {
		t.Fatalf("no session cookie: %v", resp.Header)
	}
	req, _ := http.NewRequest("GET", h.ts.URL+"/v1/session", nil)
	req.AddCookie(s.cookie)
	resp, s.info = h.send(req)
	var info api.SessionInfo
	if resp.StatusCode != 200 || json.Unmarshal(s.info, &info) != nil || info.CSRF == "" {
		t.Fatalf("session.get: %d %s", resp.StatusCode, s.info)
	}
	s.csrf = info.CSRF
	return s
}

func (s appWebSession) post(t *testing.T, h *harness, path string, body any) (*http.Response, []byte) {
	t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", h.ts.URL+path, bytes.NewReader(data))
	req.AddCookie(s.cookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(api.HeaderCSRF, s.csrf)
	return h.send(req)
}

// The menu bar app decides approvals in a web session opened with its token, which the server
// allows where no proxy login (Cloudflare Access) is configured: session.get says so (people),
// and the decision is recorded under the token's name. The token as a bearer may not decide.
func TestMacOSAppDecides(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	agent := h.token("agent", "submit")
	app := h.token("menubar", "operate")
	reader := h.token("viewer", "read")
	sha := strings.Repeat("c", 40)
	subject := "branch:feature/login"
	var a api.Approval
	h.call("POST", approvalPath(subject, "/request"), agent, api.ApprovalRequest{Summary: "s", Title: "Login form", HeadSHA: sha,
		Labels: map[string]string{"agent": "coder"}}, &a)
	if a.State != api.ApprovalPending || a.Agent == nil || a.Agent.Agent != "coder" {
		t.Fatalf("request: %+v", a)
	}
	decide := api.DecideRequest{Decision: api.ApprovalApproved, Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}

	// Not with the token as a bearer.
	e, _ := h.fail("POST", approvalPath(subject, "/decide"), app, decide, api.CodePersonRequired)
	if e.Next == "" {
		t.Fatalf("person_required without a next step: %+v", e)
	}
	s := appSession(t, h, app)
	var info api.SessionInfo
	json.Unmarshal(s.info, &info)
	if !info.People || info.User != "menubar" || !slices.Contains(info.Scopes, "operate") {
		t.Fatalf("session.get: %s", s.info)
	}
	// Without the CSRF token: refused.
	noCSRF := s
	noCSRF.csrf = ""
	if resp, data := noCSRF.post(t, h, approvalPath(subject, "/decide"), decide); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("decide without CSRF: %d %s", resp.StatusCode, data)
	}
	resp, data := s.post(t, h, approvalPath(subject, "/decide"), decide)
	if resp.StatusCode != 200 {
		t.Fatalf("decide: %d %s", resp.StatusCode, data)
	}
	json.Unmarshal(data, &a)
	if a.State != api.ApprovalApproved || a.Decision == nil || a.Decision.By != "menubar" {
		t.Fatalf("decided: %+v", a)
	}
	// A read token's session is no person with operate: forbidden.
	rs := appSession(t, h, reader)
	h.call("POST", approvalPath(subject, "/request"), agent, api.ApprovalRequest{Summary: "again", HeadSHA: sha}, &a)
	decide = api.DecideRequest{Decision: api.ApprovalChangesRequested, Comment: "Make it darker.", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA}
	if resp, data := rs.post(t, h, approvalPath(subject, "/decide"), decide); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("decide with a read session: %d %s", resp.StatusCode, data)
	}
	if resp, data := s.post(t, h, "/v1/projects/demo/approvals/"+url.PathEscape(subject)+"/decide", decide); resp.StatusCode != 200 {
		t.Fatalf("changes requested: %d %s", resp.StatusCode, data)
	}
	h.call("GET", approvalPath(subject, ""), app, nil, &a)
	if a.State != api.ApprovalChangesRequested || a.Decision.Comment != "Make it darker." {
		t.Fatalf("decision: %+v", a)
	}
}
