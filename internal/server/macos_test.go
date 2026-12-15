package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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
			Repo: "github.com/example-org/app", Title: title, Labels: agent, DedupeKey: &never, NoCache: true}, &sub)
		return sub.Job
	}
	lease := func(want string) api.Lease {
		var l api.Lease
		h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 5000, Running: []string{}}, &l)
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
	// The Mac's latest host sample: its VM's disk, the one jobs fill, is below min_free_disk
	// (machine.disk_low), the Mac's own has room. Before the last submit, so the newest
	// event stays a job's.
	cpu, memUsed, vmFree, macFree := 18.0, int64(22<<30), int64(43<<30)/10, int64(29<<30)
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{CPUPercent: &cpu, CPUs: 12, MemTotal: 36 << 30, MemUsed: &memUsed,
		RuntimeCPUs: 6, RuntimeMemTotal: 8 << 30, DiskTotal: 60 << 30, DiskFree: &vmFree, HostDiskTotal: 926 << 30, HostDiskFree: &macFree}, &api.StatsReply{})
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

	checkMacOSScopes(t, h, app, reader, running.ID)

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

// checkMacOSScopes checks what docs/macos-app.md says each scope gives the app, on a project with
// vcs and the default vcs.expose (operate): read sees jobs, machines and the event stream but no
// approval of the project's pull requests, and may not cancel or pause; operate sees the
// approvals. The app never decides: approvals open in the web UI.
func checkMacOSScopes(t *testing.T, h *harness, operate, read, jobID string) {
	t.Helper()
	var list []api.Approval
	h.call("GET", "/v1/approvals", operate, nil, &list)
	if len(list) != 1 {
		t.Fatalf("approvals with operate: %d, want 1", len(list))
	}
	h.call("GET", "/v1/approvals", read, nil, &list)
	if len(list) != 0 {
		t.Fatalf("approvals with read below vcs.expose: %+v, want none", list)
	}
	var jobs []api.Job
	h.call("GET", "/v1/jobs?limit=50", read, nil, &jobs)
	var machines []api.Machine
	h.call("GET", "/v1/machines", read, nil, &machines)
	if len(jobs) == 0 || len(machines) != 1 {
		t.Fatalf("read: %d jobs, %d machines", len(jobs), len(machines))
	}
	if sse := readSSE(t, h, read, "?since=0&types=job.queued", 1); !slices.Contains(sseTypes(sse), "job.queued") {
		t.Fatalf("read: no event stream: %q", sse)
	}
	h.fail("POST", "/v1/jobs/"+jobID+"/cancel", read, api.CancelRequest{}, api.CodeForbidden)
	h.fail("POST", "/v1/machines/"+machines[0].Name+"/pause", read, nil, api.CodeForbidden)
	h.fail("GET", "/v1/work?project=demo", read, nil, api.CodeForbidden)
}
