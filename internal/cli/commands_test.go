package cli

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/client/clienttest"
	"github.com/sunamity/pitlane/internal/report"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRunSnapshotsUploadsAndExits(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	ta := newTestApp(t, f)
	repo := ta.home
	gitRun(t, repo, "init", "-q")
	os.WriteFile(filepath.Join(repo, ".pitlane.yml"), []byte("project: demo\n"), 0o644)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "init")
	os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("x"), 0o644)
	// The branch and origin go into the request; the agent labels default from the environment.
	gitRun(t, repo, "checkout", "-q", "-b", "feature/vat")
	gitRun(t, repo, "remote", "add", "origin", "https://bot:secret@git.example.com/example-org/app.git")
	ta.env["PITLANE_SESSION"], ta.env["PITLANE_AGENT"], ta.env["PITLANE_LINK"] = "s-1", "coder", "https://agents.example.com/s-1"

	var negotiated string
	f.OnNegotiate = func(project string, r api.NegotiateRequest) api.NegotiateResult {
		negotiated = r.Commit
		return api.NegotiateResult{Present: false, Tips: []string{}}
	}
	var bundle []byte
	f.OnUpload = func(project string, b []byte) (api.UploadResult, *api.Error) {
		bundle = b
		return api.UploadResult{Commits: []string{negotiated}}, nil
	}
	go func() {
		waitFor(t, "submit", hasJob(f, "j1"))
		f.Start("j1", "m1")
		f.AppendLog("j1", "hello from remote\n")
		f.Finish("j1", api.StateFailed, clienttest.Exit(7), "")
	}()
	code := ta.run("run", "--digest=false", "--label", "requester=me", "--label", "agent=given", "--", "go", "test", "-run", "it's")
	if code != 7 {
		t.Fatalf("exit %d, stderr %s", code, ta.errb.String())
	}
	if ta.out.String() != "hello from remote\n" {
		t.Fatalf("stdout %q", ta.out.String())
	}
	var req api.SubmitRequest
	json.Unmarshal(f.CallsOf("jobs.submit")[0].Body, &req)
	if req.Project != "demo" || req.Scope != "run" || req.Command != `go test -run 'it'"'"'s'` || req.Labels["requester"] != "me" ||
		req.Labels["agent"] != "given" || req.Labels["session"] != "s-1" || req.Labels["link"] != "https://agents.example.com/s-1" ||
		req.Labels["model"] != "" || req.Branch != "feature/vat" || req.Repo != "git.example.com/example-org/app" ||
		req.SupersedeKey != "branch=feature/vat session=s-1" {
		t.Fatalf("request %+v", req)
	}
	head := gitRun(t, repo, "rev-parse", "HEAD")
	if req.Commit != negotiated || req.Commit == head || !strings.HasPrefix(string(bundle), "# v2 git bundle") {
		t.Fatalf("commit %s negotiated %s head %s", req.Commit, negotiated, head)
	}
	if gitRun(t, repo, "rev-parse", req.Commit+"^") != head {
		t.Fatal("snapshot parent is not HEAD")
	}
	// run needs a project and a command or scope
	ta2 := newTestApp(t, f)
	if code := ta2.run("run", "--project", "p"); code != ExitUsage {
		t.Fatal(code)
	}
}

// An agent (PITLANE_AGENT set) gets the short result by default: no streamed log, the parsed
// failures and the log lines around the first error; --json carries it as digest.
func TestRunDigest(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	ta := newTestApp(t, f)
	repo := ta.home
	gitRun(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, ".pitlane.yml"), []byte("project: demo\n"), 0o644)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "init")
	ta.env["PITLANE_AGENT"], ta.env["PITLANE_SESSION"] = "coder", "s-2"
	f.OnNegotiate = func(string, api.NegotiateRequest) api.NegotiateResult { return api.NegotiateResult{Present: true} }
	finish := func(id string) {
		waitFor(t, "submit", hasJob(f, id))
		f.Start(id, "m1")
		f.AppendLog(id, "building\n--- FAIL: TestVAT (0.01s)\n    vat_test.go:21: got 20, want 21\nFAIL\n")
		f.Finish(id, api.StateFailed, clienttest.Exit(1), "")
	}
	go finish("j1")
	if code := ta.run("run", "--scope", "unit"); code != 1 {
		t.Fatalf("exit %d, stderr %s", code, ta.errb.String())
	}
	out := ta.out.String()
	if !strings.HasPrefix(out, "j1 demo/unit @ ") || !strings.Contains(out, "FAIL TestVAT  vat_test.go:21") ||
		!strings.Contains(out, "got 20, want 21") || !strings.Contains(out, "| --- FAIL: TestVAT") {
		t.Fatalf("stdout %q", out)
	}
	var req api.SubmitRequest
	json.Unmarshal(f.CallsOf("jobs.submit")[0].Body, &req)
	if req.SupersedeKey != "branch=main session=s-2" {
		t.Fatalf("supersede key %q", req.SupersedeKey)
	}

	mark := len(ta.out.String())
	go finish("j2")
	if code := ta.run("run", "--scope", "unit", "--json", "--no-supersede"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	var res struct {
		Result string          `json:"result"`
		Job    json.RawMessage `json:"job"`
		Digest report.Digest   `json:"digest"`
	}
	js := ta.out.String()[mark:]
	if err := json.Unmarshal([]byte(js), &res); err != nil {
		t.Fatalf("%v: %s", err, js)
	}
	if res.Result != "exit" || res.Job != nil || res.Digest.Job != "j2" || len(res.Digest.Failures) != 1 || res.Digest.Failures[0].Line != 21 {
		t.Fatalf("json %s", js)
	}
	req = api.SubmitRequest{}
	json.Unmarshal(f.CallsOf("jobs.submit")[1].Body, &req)
	if req.SupersedeKey != "" {
		t.Fatalf("--no-supersede sent %q", req.SupersedeKey)
	}

	// pitlane wait --digest
	mark = len(ta.out.String())
	if code := ta.run("wait", "j2"); code != 1 || !strings.Contains(ta.out.String()[mark:], "FAIL TestVAT") {
		t.Fatalf("wait: %d %q", code, ta.out.String()[mark:])
	}
}

func TestShellJoin(t *testing.T) {
	for in, want := range map[string]string{
		"make test":          "make test",
		"echo a b|it's":      `echo 'a b' 'it'"'"'s'`,
		"x --flag=1 path/to": "x --flag=1 path/to",
	} {
		var args []string
		if in == "echo a b|it's" {
			args = []string{"echo", "a b", "it's"}
		} else {
			args = strings.Fields(in)
		}
		if in == "make test" {
			args = []string{"make test"} // a single argument passes through
		}
		if got := shellJoin(args); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestLaunchdPlist(t *testing.T) {
	p := LaunchdPlist("/Applications/A & B/pitlane", "/Users/dev")
	var v struct {
		Dict struct {
			Keys    []string `xml:"key"`
			Strings []string `xml:"string"`
			Array   []string `xml:"array>string"`
			Env     struct {
				Keys    []string `xml:"key"`
				Strings []string `xml:"string"`
			} `xml:"dict"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal([]byte(p), &v); err != nil {
		t.Fatalf("invalid XML: %v\n%s", err, p)
	}
	if v.Dict.Array[0] != "/Applications/A & B/pitlane" || v.Dict.Array[1] != "agent" {
		t.Fatalf("args %v", v.Dict.Array)
	}
	for _, want := range []string{"<key>Label</key>\n\t<string>dev.pitlane.agent</string>", "<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<true/>", "<string>/Users/dev/Library/Logs/pitlane-agent.log</string>", "A &amp; B"} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	// launchd's own PATH lacks Homebrew and /usr/local/bin (docker, credential helpers): the
	// agent gets them, and the binary's directory, XML-escaped.
	wantPath := "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:/Applications/A & B"
	if len(v.Dict.Env.Keys) != 1 || v.Dict.Env.Keys[0] != "PATH" || v.Dict.Env.Strings[0] != wantPath {
		t.Fatalf("EnvironmentVariables %+v, want PATH=%s", v.Dict.Env, wantPath)
	}
	// A binary in one of those directories is not listed twice.
	v.Dict.Env.Keys, v.Dict.Env.Strings = nil, nil
	if err := xml.Unmarshal([]byte(LaunchdPlist("/opt/homebrew/bin/pitlane", "/Users/dev")), &v); err != nil {
		t.Fatal(err)
	}
	if v.Dict.Env.Strings[0] != "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" {
		t.Fatalf("PATH %q", v.Dict.Env.Strings[0])
	}
}

func TestSystemdUnits(t *testing.T) {
	sys := SystemdUnit("/opt/pit lane/pitlane", "/root", true)
	for _, want := range []string{`ExecStart="/opt/pit lane/pitlane" agent`, `Environment="HOME=/root"`, "Restart=always",
		"WantedBy=multi-user.target", "After=network-online.target docker.service"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system unit lacks %q:\n%s", want, sys)
		}
	}
	user := SystemdUnit(`/home/u/100%/pit"lane`, "/home/u", false)
	if !strings.Contains(user, `ExecStart="/home/u/100%%/pit\"lane" agent`) || !strings.Contains(user, "WantedBy=default.target") {
		t.Errorf("user unit:\n%s", user)
	}
}

func TestMachineJoinLinuxUserAndLeave(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box", Labels: []string{"linux", "big"}}, Token: "machine-secret"}
	ta := newTestApp(t, nil)
	code := ta.run("machine", "join", "--server", f.URL, "--code", "C0DE", "--cpus", "6", "--memory", "16GiB", "--jobs", "2", "--label", "linux,big")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	var jr api.JoinRequest
	json.Unmarshal(f.CallsOf("machines.join")[0].Body, &jr)
	if jr.Code != "C0DE" || jr.Name != "box" || jr.Budget.CPUs != 6 || jr.Budget.Memory != "16GiB" || jr.Budget.Jobs != 2 || len(jr.Labels) != 2 || f.CallsOf("machines.join")[0].Auth != "" {
		t.Fatalf("join request %+v", jr)
	}
	cfgPath := filepath.Join(ta.home, ".config", "pitlane", "agent.yaml")
	st, err := os.Stat(cfgPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("agent config: %v %v", err, st)
	}
	cfg, _ := agent.LoadConfig(cfgPath)
	if cfg.Budget.Jobs != 2 {
		t.Fatal("join did not save the requested job limit")
	}
	if cfg.Token != "machine-secret" || cfg.Server != f.URL || cfg.Name != "box" || cfg.Budget.Memory != "16GiB" {
		t.Fatalf("config %+v", cfg)
	}
	unit := filepath.Join(ta.home, ".config", "systemd", "user", "pitlane-agent.service")
	b, err := os.ReadFile(unit)
	if err != nil || !strings.Contains(string(b), `ExecStart="/opt/pit lane/pitlane" agent`) || !strings.Contains(string(b), "WantedBy=default.target") {
		t.Fatalf("unit %v:\n%s", err, b)
	}
	cmds := strings.Join(ta.commands(), "\n")
	if !strings.Contains(cmds, "systemctl --user daemon-reload") || !strings.Contains(cmds, "systemctl --user enable --now pitlane-agent.service") {
		t.Fatalf("commands:\n%s", cmds)
	}

	if code := ta.run("machine", "leave"); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("unit not removed")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatal("config not removed")
	}
	if !strings.Contains(strings.Join(ta.commands(), "\n"), "systemctl --user disable --now pitlane-agent.service") {
		t.Fatal("service not stopped")
	}
	if !strings.Contains(ta.out.String(), "pitlane machine remove box") {
		t.Fatalf("stdout %s", ta.out.String())
	}
}

func TestMachineJoinDarwinAndRoot(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "mac"}, Token: "t"}
	ta := newTestApp(t, nil)
	ta.GOOS, ta.UID = "darwin", 501
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	var jr api.JoinRequest
	json.Unmarshal(f.CallsOf("machines.join")[0].Body, &jr)
	if jr.Budget.Memory != "8GiB" || !strings.HasPrefix(jr.Platform, "darwin/") || jr.Name != "box" {
		t.Fatalf("defaults %+v", jr)
	}
	plist := filepath.Join(ta.home, "Library", "LaunchAgents", "dev.pitlane.agent.plist")
	if b, err := os.ReadFile(plist); err != nil || !strings.Contains(string(b), "<string>/opt/pit lane/pitlane</string>") {
		t.Fatalf("plist %v %s", err, b)
	}
	cmds := ta.commands()
	want := []string{"sysctl -n hw.memsize", "launchctl bootout gui/501/dev.pitlane.agent", "launchctl bootstrap gui/501 " + plist}
	if strings.Join(cmds, "|") != strings.Join(want, "|") {
		t.Fatalf("commands %q", cmds)
	}

	root := newTestApp(t, nil)
	root.UID = 0
	if code := root.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB"); code != 0 {
		t.Fatal(code)
	}
	if b, err := os.ReadFile(filepath.Join(root.SystemUnitDir, "pitlane-agent.service")); err != nil || !strings.Contains(string(b), "WantedBy=multi-user.target") || !strings.Contains(string(b), "HOME="+root.home) {
		t.Fatalf("system unit %v %s", err, b)
	}
	if !strings.Contains(strings.Join(root.commands(), "|"), "systemctl enable --now pitlane-agent.service") {
		t.Fatal(root.commands())
	}

	noSvc := newTestApp(t, nil)
	if code := noSvc.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service"); code != 0 || len(noSvc.commands()) != 0 {
		t.Fatalf("--no-service ran %v", noSvc.commands())
	}
}

func TestCommandsAgainstFake(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "test-token"
	ta := newTestApp(t, f)
	id := f.AddJob(api.Job{Project: "p", Scope: "s", Commit: sha, Labels: map[string]string{"branch": "x"}, State: api.StateRunning, Machine: "m1"})

	reset := func() { ta.out.b.Reset(); ta.errb.b.Reset() }
	expect := func(code int, args ...string) string {
		t.Helper()
		reset()
		if got := ta.run(args...); got != code {
			t.Fatalf("%v: exit %d want %d\nstdout %s\nstderr %s", args, got, code, ta.out.String(), ta.errb.String())
		}
		return ta.out.String()
	}

	if out := expect(0, "jobs"); !strings.Contains(out, id) || !strings.Contains(out, "branch=x") {
		t.Fatalf("jobs: %s", out)
	}
	var jobs []api.Job
	if err := json.Unmarshal([]byte(expect(0, "jobs", "--json", "--state", "running")), &jobs); err != nil || len(jobs) != 1 {
		t.Fatalf("jobs --json: %v", err)
	}
	if out := expect(0, "job", id); !strings.Contains(out, "m1") {
		t.Fatal(out)
	}
	// interspersed flags after positionals
	f.AppendLog(id, "abc\n")
	f.Finish(id, api.StatePassed, clienttest.Exit(0), "")
	logPath := filepath.Join(t.TempDir(), "wait.log")
	expect(0, "wait", id, "--log", logPath)
	if b, _ := os.ReadFile(logPath); string(b) != "abc\n" {
		t.Fatalf("wait --log %q", b)
	}
	if out := expect(0, "logs", id); out != "abc\n" {
		t.Fatalf("logs %q", out)
	}
	expect(0, "cancel", "--label", "branch=x", "--reason", "superseded")
	var cr api.CancelRequest
	json.Unmarshal(f.CallsOf("jobs.cancel_matching")[0].Body, &cr)
	if cr.Filter == nil || cr.Filter.Labels["branch"] != "x" || cr.Reason != "superseded" {
		t.Fatalf("cancel %+v", cr)
	}
	expect(ExitUsage, "cancel")
	expect(ExitUsage, "cancel", id, "--label", "a=b")

	// settings set is get-modify-put
	f.Canned["settings.get"] = api.Settings{Limits: map[string]int{"full": 1, "gpu": 2}, LeaseTTL: "30s", MaxAttempts: 2}
	f.Canned["settings.put"] = api.Settings{}
	expect(0, "settings", "set", "--limit", "full=3", "--limit", "gpu=", "--max-attempts", "4")
	var put api.Settings
	json.Unmarshal(f.CallsOf("settings.put")[0].Body, &put)
	if put.Limits["full"] != 3 || len(put.Limits) != 1 || put.LeaseTTL != "30s" || put.MaxAttempts != 4 {
		t.Fatalf("settings.put %+v", put)
	}
	expect(ExitUsage, "settings", "--limit", "a=1")
	if out := expect(0, "settings"); !strings.Contains(out, "full=1 gpu=2") {
		t.Fatal(out)
	}

	// project apply from YAML, dry run
	spec := filepath.Join(t.TempDir(), "p.yml")
	os.WriteFile(spec, []byte("project: example\nimage: registry.example.invalid/test:1\nscopes:\n  light:\n    command: ./check.sh\n    cost: {cpus: 2, memory: 6GiB}\n"), 0o644)
	f.Canned["projects.apply"] = api.ApplyResult{Changed: true, DryRun: true, Diff: "+image: x\n", Project: api.Project{Version: 2}}
	if out := expect(0, "project", "apply", spec, "--dry-run"); !strings.Contains(out, "+image: x") || !strings.Contains(out, "would be version 2") {
		t.Fatal(out)
	}
	c := f.CallsOf("projects.apply")[0]
	var ar api.ApplyRequest
	json.Unmarshal(c.Body, &ar)
	if c.Path["project"] != "example" || !ar.DryRun || ar.Spec.Scopes["light"].Cost.Memory != "6GiB" {
		t.Fatalf("apply %+v %+v", c.Path, ar)
	}
	os.WriteFile(spec, []byte("project: example\nimgae: typo\n"), 0o644)
	expect(ExitUsage, "project", "apply", spec)
	// the documented example carries server limits: tolerated with a hint; JSON works too
	os.WriteFile(spec, []byte("project: example\nimage: i\nscopes: {full: {cost: {cpus: 6, memory: 24GiB, class: full}}}\nlimits: { full: 1 }\n"), 0o644)
	expect(0, "project", "apply", spec, "--dry-run")
	if !strings.Contains(ta.errb.String(), "pitlane settings set --limit full=1") {
		t.Fatalf("no limits hint: %s", ta.errb.String())
	}
	os.WriteFile(spec, []byte(`{"project":"example","image":"i","scopes":{"s":{"cost":{"cpus":1,"memory":"1GiB"}}}}`), 0o644)
	expect(0, "project", "apply", spec)
	var ar2 api.ApplyRequest
	json.Unmarshal(f.CallsOf("projects.apply")[2].Body, &ar2)
	if len(ar2.Spec.Scopes) != 1 || ar2.Spec.Scopes["s"].Cost.CPUs != 1 || ar2.DryRun {
		t.Fatalf("json apply %+v", ar2)
	}

	f.Canned["tokens.create"] = api.Token{Name: "ci", Scopes: []string{"submit"}, Secret: "s3cret"}
	if out := expect(0, "token", "create", "ci", "--scope", "submit"); strings.TrimSpace(out) != "s3cret" {
		t.Fatal(out)
	}
	expect(0, "token", "revoke", "ci")
	if f.CallsOf("tokens.revoke")[0].Path["name"] != "ci" {
		t.Fatal("revoke path")
	}

	f.Events = []api.Event{{Seq: 1, Type: api.EvJobQueued, JobID: id, At: time.Unix(0, 0)}, {Seq: 2, Type: api.EvJobFinished, JobID: id}}
	if out := expect(0, "events", "--since", "1", "--json"); strings.Count(out, "\n") != 1 || !strings.Contains(out, `"job.finished"`) {
		t.Fatalf("events %q", out)
	}
	cpu, used, free, vmFree, macFree := 63.4, int64(41<<30), int64(29<<30), int64(4<<30), int64(300<<30)
	f.Canned["machines.list"] = []api.Machine{
		{Name: "build-box", State: "active", Online: true, Budget: api.Budget{CPUs: 4, Memory: "12GiB", Jobs: 1}, FreeCPUs: 3, FreeMem: 8 << 30, FreeJobs: new(0),
			Host: &api.HostStats{CPUPercent: &cpu, MemTotal: 57 << 30, MemUsed: &used, DiskTotal: 926 << 30, DiskFree: &free}},
		{Name: "mac-bob", State: "active", Online: true, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, DiskState: api.DiskCritical, MinFreeDisk: 15 << 30,
			Host: &api.HostStats{RuntimeMemTotal: 8 << 30, DiskTotal: 60 << 30, DiskFree: &vmFree, HostDiskTotal: 926 << 30, HostDiskFree: &macFree}},
		{Name: "pc-carol", State: "active", Online: true, Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
			Host: &api.HostStats{DiskTotal: 1007 << 30, DiskFree: &vmFree, HostDiskTotal: 476 << 30, HostDiskFree: &vmFree, HostDiskName: "Windows"}},
		{Name: "mbp-alice", State: "active", Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Host: &api.HostStats{Stale: true}},
		{Name: "old-agent", State: "active", Budget: api.Budget{CPUs: 2, Memory: "4GiB"}},
		{Name: "pc-dave", State: "active", Online: true, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Unhealthy: "Docker not responding: docker: 503: Docker Desktop is unable to start"},
		{Name: "pc-erin", State: "active", Online: true, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, InfraErrors: 3,
			Quarantine: &api.Quarantine{Reason: "helper image: no space left on device", Until: time.Now().Add(12 * time.Minute), Wait: "15m"}},
		{Name: "pc-finn", State: "active", Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Quarantine: &api.Quarantine{Reason: "x", Trial: true}},
	}
	if out := expect(0, "machines"); !strings.Contains(out, "HOST") || !strings.Contains(out, "63% cpu, 41GiB/57GiB") ||
		!strings.Contains(out, "4 cpu / 12GiB / 1 job") || !strings.Contains(out, "3 cpu / 8GiB / 0 jobs") ||
		!strings.Contains(out, "stale") || !regexp.MustCompile(`old-agent\s+active\s+no\s+-\s+2 cpu`).MatchString(out) ||
		!strings.Contains(out, "41GiB/57GiB, disk 29/926GiB free") || !strings.Contains(out, "active (disk full: no new jobs)") ||
		!strings.Contains(out, "vm 8GiB, disk 4/60GiB free (critical), host 300/926GiB free") ||
		!strings.Contains(out, "disk 4/1007GiB free, windows 4/476GiB free") ||
		!strings.Contains(out, "active (unhealthy: no jobs)") || !strings.Contains(out, "pc-dave is unhealthy: Docker not responding: docker: 503") ||
		!strings.Contains(out, "active (quarantined for 12m)") || !strings.Contains(out, "active (quarantined: next job is a trial)") ||
		!strings.Contains(out, "pc-erin is quarantined after infrastructure errors in a row (last: helper image: no space left on device); `pitlane machine resume pc-erin` lifts it now") {
		t.Fatalf("machines:\n%s", out)
	}
	if out := expect(0, "machines", "--json"); !regexp.MustCompile(`"free_jobs":\s*0`).MatchString(out) || strings.Count(out, "free_jobs") != 1 {
		t.Fatalf("only the capped machine has free_jobs: %s", out)
	}
	expect(0, "machine", "drain", "m1")
	if f.CallsOf("machines.drain")[0].Path["name"] != "m1" {
		t.Fatal("drain path")
	}
	expect(0, "machine", "remove", "m1")
	f.Canned["machines.set_budget"] = api.BudgetResult{Machine: api.Machine{Name: "m1", Budget: api.Budget{CPUs: 2, Memory: "4GiB"},
		MachineBudget: &api.Budget{CPUs: 8, Memory: "16GiB"}, BudgetOverride: &api.Budget{CPUs: 2, Memory: "4GiB"}, ServerBudget: true},
		Warnings: []string{"2 cpus is more than the host has (1): its jobs could be slowed down"}}
	if out := expect(0, "machine", "budget", "m1", "--cpus", "2", "--memory", "4GiB"); !strings.Contains(out, "m1: 2 cpu / 4GiB set on the server") ||
		!strings.Contains(out, "own: 8 cpu / 16GiB") || !strings.Contains(ta.errb.String(), "warning: 2 cpus is more than the host has (1)") {
		t.Fatalf("budget: %q %q", out, ta.errb.String())
	}
	if c := f.CallsOf("machines.set_budget")[0]; c.Path["name"] != "m1" || string(c.Body) != `{"cpus":2,"memory":"4GiB"}` {
		t.Fatalf("budget call: %+v %s", c, c.Body)
	}
	f.Canned["machines.set_budget"] = api.Machine{Name: "m1", Budget: api.Budget{CPUs: 8, Memory: "16GiB"}, MachineBudget: &api.Budget{CPUs: 8, Memory: "16GiB"}}
	if out := expect(0, "machine", "budget", "m1", "--reset"); !strings.Contains(out, "m1: 8 cpu / 16GiB, the machine's own") {
		t.Fatalf("budget reset: %q", out)
	}
	if c := f.CallsOf("machines.set_budget")[1]; string(c.Body) != `{"reset":true}` {
		t.Fatalf("reset call: %s", c.Body)
	}
	f.Canned["machines.set_budget"] = api.Machine{Name: "m1", Budget: api.Budget{CPUs: 8, Memory: "16GiB", Jobs: 1}, BudgetOverride: &api.Budget{Jobs: 1}}
	if out := expect(0, "machine", "budget", "m1", "--jobs", "1"); !strings.Contains(out, "1 job set on the server") || !strings.Contains(out, "in force: 8 cpu / 16GiB / 1 job") {
		t.Fatalf("jobs only: %q", out)
	}
	expect(0, "machine", "budget", "m1", "--jobs", "2", "--cpus", "4", "--memory", "8GiB")
	calls := f.CallsOf("machines.set_budget")
	if string(calls[2].Body) != `{"jobs":1}` || string(calls[3].Body) != `{"cpus":4,"memory":"8GiB","jobs":2}` {
		t.Fatalf("jobs requests: %s, %s", calls[2].Body, calls[3].Body)
	}
	expect(0, "machine", "budget", "m1", "--jobs", "0")
	if c := f.CallsOf("machines.set_budget")[4]; string(c.Body) != `{"jobs":0}` {
		t.Fatalf("clear job limit: %s", c.Body)
	}
	expect(ExitUsage, "machine", "budget", "m1", "--jobs", "0", "--reset")
	expect(ExitUsage, "machine", "budget", "m1", "--jobs", "-1")
	expect(ExitUsage, "machine", "budget", "m1", "--jobs", "1", "--reset")
	expect(ExitUsage, "machine", "budget", "m1", "--jobs", "1", "--cpus", "2")
	expect(ExitUsage, "machine", "budget", "m1", "--cpus", "2")
	expect(ExitUsage, "machine", "budget", "m1", "--reset", "--cpus", "2")
	f.Canned["machines.set_budget"] = api.Machine{Name: "m1", Budget: api.Budget{CPUs: 8, Memory: "16GiB"},
		ClassLimits: map[string]int{"full": 2, "e2e": 0}, LimitsOverride: map[string]int{"full": 2, "e2e": 0}}
	if out := expect(0, "machine", "budget", "m1", "--limit", "full=2", "--limit", "e2e=0", "--limit", "unit="); !strings.Contains(out, "class limits on this machine: e2e=0 full=2") {
		t.Fatalf("limits: %q", out)
	}
	if c := f.CallsOf("machines.set_budget")[5]; string(c.Body) != `{"limits":{"e2e":0,"full":2,"unit":-1}}` {
		t.Fatalf("limits call: %s", c.Body)
	}
	expect(ExitUsage, "machine", "budget", "m1", "--limit", "full=-1")
	expect(ExitUsage, "machine", "budget", "m1", "--limit", "full=x")
	expect(ExitUsage, "machine", "budget", "m1", "--limit", "full=1", "--reset")

	// errors: JSON shape and exit 2
	out := expect(ExitUsage, "job", "nope", "--json")
	var e struct{ Error api.Error }
	if json.Unmarshal([]byte(out), &e); e.Error.Code != api.CodeNotFound {
		t.Fatalf("error json %q", out)
	}
	expect(ExitUsage, "jobs", "--bogus")
	expect(ExitUsage, "nonsense")
	expect(0, "jobs", "--help")
}

func TestLoginDoctorSchema(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "tok"
	f.Canned["doctor"] = api.Doctor{Checks: []api.Check{{Name: "store", OK: true}}}
	ta := newTestApp(t, nil)
	if code := ta.run("doctor"); code != ExitFailed || !strings.Contains(ta.out.String(), "next: pitlane login") {
		t.Fatalf("doctor without config: %d %s", code, ta.out.String())
	}
	if code := ta.run("login", "--server", f.URL, "--token", "bad"); code != ExitUsage {
		t.Fatalf("login with a bad token: %d", code)
	}
	if code := ta.run("login", "--server", f.URL, "--token", "tok"); code != 0 {
		t.Fatalf("login: %s", ta.errb.String())
	}
	st, err := os.Stat(ta.Env.ConfigPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal("config not 0600")
	}
	fc, _ := client.LoadFile(ta.Env.ConfigPath())
	if fc.Token != "tok" || fc.Server != f.URL {
		t.Fatalf("%+v", fc)
	}
	ta.out.b.Reset()
	if code := ta.run("doctor", "--json"); code != 0 {
		t.Fatalf("doctor: %s", ta.out.String())
	}
	var d struct {
		OK     bool
		Checks []api.Check
	}
	json.Unmarshal([]byte(ta.out.String()), &d)
	if !d.OK || len(d.Checks) != 4 || d.Checks[0].Name != "version" || d.Checks[3].Name != "server: store" {
		t.Fatalf("%+v", d)
	}
	// with an agent config, local runtime checks run too
	(&agent.Config{Name: "box", Server: f.URL, DockerHost: "unix://" + filepath.Join(t.TempDir(), "none.sock")}).Save(ta.Env.AgentConfigPath())
	ta.out.b.Reset()
	if code := ta.run("doctor"); code != ExitFailed || !strings.Contains(ta.out.String(), "FAIL container runtime") || !strings.Contains(ta.out.String(), "next: start Docker") {
		t.Fatalf("doctor agent: %d %s", code, ta.out.String())
	}

	ta.out.b.Reset()
	if code := ta.run("schema"); code != 0 {
		t.Fatal(code)
	}
	var doc struct {
		Operations []struct{ Name string }
		EventTypes []string `json:"event_types"`
		ErrorCodes []struct {
			Code   string
			Status int
		} `json:"error_codes"`
	}
	if err := json.Unmarshal([]byte(ta.out.String()), &doc); err != nil || len(doc.Operations) != len(api.Ops) || len(doc.EventTypes) != len(api.EventTypes) || doc.ErrorCodes[0].Status != 400 {
		t.Fatalf("schema: %v", err)
	}
	ta.out.b.Reset()
	if ta.run("help", "exit-codes"); !strings.Contains(ta.out.String(), "declined <reason>") {
		t.Fatal("help exit-codes")
	}
}
