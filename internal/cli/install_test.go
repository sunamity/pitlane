package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/client/clienttest"
	"github.com/sunamity/pitlane/internal/server"
	"github.com/sunamity/pitlane/internal/tlspin"
)

func TestMachineInviteOutput(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "test-token"
	f.Canned["machines.invite"] = api.InviteResult{
		Invite:           api.Invite{Code: "plj_x"},
		Server:           "http://pitlane.example.ts.net:7420",
		InstallCommand:   "curl -fsSL http://pitlane.example.ts.net:7420/install.sh | PITLANE_JOIN_CODE=plj_x sh -s -- --server http://pitlane.example.ts.net:7420",
		GHInstallCommand: "gh release download -R example-org/pitlane -p install.sh -O - | PITLANE_JOIN_CODE=plj_x sh -s -- --server http://pitlane.example.ts.net:7420",
		JoinCommand:      "PITLANE_JOIN_CODE=plj_x pitlane machine join --server http://pitlane.example.ts.net:7420",
		Steps:            []string{"(a) one", "(b) two", "(c) three"},
		AgentPrompt:      "Add this machine to Pitlane",
		Warning:          "loopback",
	}
	ta := newTestApp(t, f)
	if code := ta.run("machine", "invite", "--share-link", "https://login.tailscale.com/admin/invite/abc"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	var req api.InviteRequest
	json.Unmarshal(f.CallsOf("machines.invite")[0].Body, &req)
	if req.ShareLink != "https://login.tailscale.com/admin/invite/abc" {
		t.Fatalf("request %+v", req)
	}
	out := ta.out.String()
	for _, want := range []string{"curl -fsSL http://pitlane.example.ts.net:7420/install.sh | PITLANE_JOIN_CODE=plj_x sh -s --", "(a) one", "(b) two", "(c) three", "pitlane machine join --server"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(ta.errb.String(), "warning: loopback") {
		t.Errorf("stderr %q", ta.errb.String())
	}

	if strings.Contains(out, "Add this machine to Pitlane") {
		t.Errorf("the prompt only comes with --prompt:\n%s", out)
	}

	// A plain invite leaves the expiry to the server (24h).
	if req.TTL != "" {
		t.Fatalf("plain invite sent ttl %q", req.TTL)
	}

	// --prompt prints the prompt alone, for a coding agent on the new machine, with a 1h code.
	ta.out.b.Reset()
	if code := ta.run("machine", "invite", "--prompt"); code != 0 || ta.out.String() != "Add this machine to Pitlane\n" {
		t.Fatalf("--prompt: exit %d %q", code, ta.out.String())
	}
	req = api.InviteRequest{}
	json.Unmarshal(f.CallsOf("machines.invite")[1].Body, &req)
	if req.TTL != "1h" {
		t.Fatalf("--prompt sent ttl %q, want 1h", req.TTL)
	}
	// An explicit --ttl wins.
	ta.out.b.Reset()
	if code := ta.run("machine", "invite", "--prompt", "--ttl", "3h"); code != 0 {
		t.Fatal(code)
	}
	req = api.InviteRequest{}
	json.Unmarshal(f.CallsOf("machines.invite")[2].Body, &req)
	if req.TTL != "3h" {
		t.Fatalf("--prompt --ttl 3h sent ttl %q", req.TTL)
	}
	// --prompt --json puts the prompt at the top level.
	ta.out.b.Reset()
	if code := ta.run("machine", "invite", "--prompt", "--json"); code != 0 {
		t.Fatal(code)
	}
	var pj struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(ta.out.String()), &pj); err != nil || pj.Prompt != "Add this machine to Pitlane" {
		t.Fatalf("--prompt --json: %v %q", err, ta.out.String())
	}

	ta.out.b.Reset()
	if code := ta.run("machine", "invite", "--json"); code != 0 {
		t.Fatal(code)
	}
	var j struct {
		Invite         api.InviteResult `json:"invite"`
		Command        string           `json:"command"`
		InstallCommand string           `json:"install_command"`
	}
	if err := json.Unmarshal([]byte(ta.out.String()), &j); err != nil || j.Invite.Code != "plj_x" || j.InstallCommand == "" || !strings.HasPrefix(j.Command, "PITLANE_JOIN_CODE=plj_x pitlane machine join") {
		t.Fatalf("json %v %+v", err, j)
	}
}

func TestMachineJoinPullsHelperImage(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box"}, Token: "t"}

	ta := newTestApp(t, nil)
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	if len(ta.pulls) != 1 || ta.pulls[0] != agent.DefaultHelperImage() || ta.errb.String() != "" {
		t.Fatalf("pulls %q stderr %q", ta.pulls, ta.errb.String())
	}
	pinned := newTestApp(t, nil)
	if code := pinned.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service", "--helper-image", "registry.example.com/base:v1"); code != 0 {
		t.Fatal(code)
	}
	if cfg, _ := agent.LoadConfig(pinned.Env.AgentConfigPath()); cfg.HelperImage != "registry.example.com/base:v1" || pinned.pulls[0] != "registry.example.com/base:v1" {
		t.Fatalf("--helper-image: %+v %q", cfg, pinned.pulls)
	}

	// The server lacks the base image: the join still succeeds, with the fix, and no registry
	// login is ever suggested.
	denied := newTestApp(t, nil)
	denied.pullErr = errors.New("download pitlane-base-linux-amd64.tar from the server: 404 Not Found")
	if code := denied.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB"); code != 0 {
		t.Fatalf("exit %d: %s", code, denied.errb.String())
	}
	errs := denied.errb.String()
	for _, want := range []string{"warning: cannot get " + agent.DefaultHelperImage(), "pitlane release fetch"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errs)
		}
	}
	for _, never := range []string{"docker login", "ghcr", "read:packages"} {
		if strings.Contains(errs+denied.out.String(), never) {
			t.Errorf("join output mentions %q:\n%s", never, errs)
		}
	}
	if !strings.Contains(denied.out.String(), "Installed systemd user unit") {
		t.Fatalf("the service must still be installed: %s", denied.out.String())
	}

	// --json stays valid JSON on stdout and reports the failure.
	js := newTestApp(t, nil)
	js.pullErr = errors.New("cannot connect to the Docker daemon")
	if code := js.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service", "--json"); code != 0 {
		t.Fatal(code)
	}
	var res struct {
		HelperImage struct {
			OK   bool
			Next string
		} `json:"helper_image"`
	}
	if err := json.Unmarshal([]byte(js.out.String()), &res); err != nil || res.HelperImage.OK || !strings.Contains(res.HelperImage.Next, "pitlane release fetch") {
		t.Fatalf("json %v %s", err, js.out.String())
	}
}

// The join code can come from PITLANE_JOIN_CODE or stdin (--code -), off the command line.
func TestMachineJoinCodeSources(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box"}, Token: "t"}
	sent := func() string {
		calls := f.CallsOf("machines.join")
		var req api.JoinRequest
		json.Unmarshal(calls[len(calls)-1].Body, &req)
		return req.Code
	}

	env := newTestApp(t, nil)
	env.env["PITLANE_JOIN_CODE"] = "plj_env"
	if code := env.run("machine", "join", "--server", f.URL, "--memory", "4GiB", "--no-service"); code != 0 || sent() != "plj_env" {
		t.Fatalf("env: exit %d, code %q: %s", code, sent(), env.errb.String())
	}
	// An explicit --code wins over the environment.
	if code := env.run("machine", "join", "--server", f.URL, "--code", "plj_flag", "--memory", "4GiB", "--no-service"); code != 0 || sent() != "plj_flag" {
		t.Fatalf("flag: exit %d, code %q", code, sent())
	}

	stdin := newTestApp(t, nil)
	stdin.Stdin = strings.NewReader("plj_stdin\n")
	if code := stdin.run("machine", "join", "--server", f.URL, "--code", "-", "--memory", "4GiB", "--no-service"); code != 0 || sent() != "plj_stdin" {
		t.Fatalf("stdin: exit %d, code %q: %s", code, sent(), stdin.errb.String())
	}
	empty := newTestApp(t, nil)
	if code := empty.run("machine", "join", "--server", f.URL, "--code", "-", "--memory", "4GiB", "--no-service"); code != ExitUsage || !strings.Contains(empty.errb.String(), "no join code on stdin") {
		t.Fatalf("empty stdin: exit %d: %s", code, empty.errb.String())
	}
	noServer := newTestApp(t, nil)
	if code := noServer.run("machine", "join", "--memory", "4GiB"); code != ExitUsage || !strings.Contains(noServer.errb.String(), "--server is required") {
		t.Fatalf("no server: exit %d: %s", code, noServer.errb.String())
	}
}

// Without a code, join asks to join, shows the verification code, waits for the approval and
// then writes the machine the server approved.
func TestMachineJoinRequestMode(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.request"] = api.JoinAskResult{ID: "jr_1", Secret: "plr_s", Verify: "KITE-4821"}
	f.JoinStatuses = []api.JoinRequestStatus{{State: api.RequestPending}, {State: api.RequestPending},
		{State: api.RequestJoined, Machine: &api.Machine{Name: "studio", Budget: api.Budget{CPUs: 2, Memory: "6GiB", Jobs: 1}, Labels: []string{"gpu"}}}}

	ta := newTestApp(t, nil)
	if code := ta.run("machine", "join", "--server", f.URL, "--memory", "4GiB", "--jobs", "3", "--label", "mac", "--no-service"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	out := ta.out.String()
	for _, want := range []string{"Waiting for approval… verification code KITE-4821", "`pitlane machine approve KITE-4821`", "Machines → Pending", `Joined as "studio" (2 cpu / 6GiB / 1 job)`} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	var ask api.JoinAsk
	json.Unmarshal(f.CallsOf("machines.request")[0].Body, &ask)
	if ask.Name != "box" || ask.Budget.Memory != "4GiB" || ask.Budget.Jobs != 3 || strings.Join(ask.Labels, ",") != "mac" || ask.Platform == "" || ask.InstallID == "" || len(ask.TokenHash) != 64 {
		t.Fatalf("request: %+v", ask)
	}
	polls := f.CallsOf("machines.request_status")
	if len(polls) != 3 || polls[0].Path["id"] != "jr_1" || polls[0].Header.Get(api.HeaderRequestSecret) != "plr_s" || polls[0].Auth != "" ||
		polls[0].Query["wait_ms"][0] != "60000" {
		t.Fatalf("polls: %+v", polls)
	}
	cfg, err := agent.LoadConfig(ta.Env.AgentConfigPath())
	// The machine made its token: the request carried only its hash, and no call carried the token.
	if err != nil || !strings.HasPrefix(cfg.Token, "plm_") || api.HashSecret(cfg.Token) != ask.TokenHash || cfg.Name != "studio" ||
		cfg.Budget != (api.Budget{CPUs: 2, Memory: "6GiB", Jobs: 1}) || strings.Join(cfg.Labels, ",") != "gpu" || cfg.InstallID != ask.InstallID {
		t.Fatalf("agent config: %+v %v", cfg, err)
	}
	for _, call := range f.Calls {
		if strings.Contains(string(call.Body), cfg.Token) || strings.Contains(fmt.Sprint(call.Header, call.Query), cfg.Token) {
			t.Fatalf("%s carried the machine token", call.Op)
		}
	}

	// Rejected (or expired): a clear error, and nothing is written.
	f.Errors["machines.request_status"] = api.E(api.CodeJoinRejected, "ask the server's admin", "join request KITE-4821 was rejected by admin")
	rej := newTestApp(t, nil)
	if code := rej.run("machine", "join", "--server", f.URL, "--memory", "4GiB", "--no-service"); code == 0 ||
		!strings.Contains(rej.errb.String(), "join_rejected: join request KITE-4821 was rejected") {
		t.Fatalf("rejected: exit %d: %s", code, rej.errb.String())
	}
	if _, err := os.Stat(rej.Env.AgentConfigPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a rejected join wrote %s: %v", rej.Env.AgentConfigPath(), err)
	}
	if len(rej.pulls) != 0 || len(rej.commands()) != 0 {
		t.Fatalf("a rejected join did something: %q %q", rej.pulls, rej.commands())
	}

	// Not approved within --wait.
	delete(f.Errors, "machines.request_status")
	f.JoinStatuses = nil
	slow := newTestApp(t, nil)
	if code := slow.run("machine", "join", "--server", f.URL, "--memory", "4GiB", "--wait", "50ms", "--no-service"); code == 0 ||
		!strings.Contains(slow.errb.String(), "join_pending") {
		t.Fatalf("timeout: exit %d: %s", code, slow.errb.String())
	}
}

func TestMachineRequestsApproveReject(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["machines.requests"] = []api.MachineRequest{{ID: "jr_1", Verify: "KITE-4821", Name: "box", Platform: "darwin/arm64",
		Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Labels: []string{"mac"}, Source: "100.64.0.7", CreatedAt: time.Now().Add(-3 * time.Minute)}}
	f.Canned["machines.approve"] = api.MachineRequest{ID: "jr_1", Verify: "KITE-4821", State: api.RequestApproved, Name: "studio", Budget: api.Budget{CPUs: 3, Memory: "8GiB", Jobs: 1}}
	f.Canned["machines.reject"] = api.MachineRequest{ID: "jr_1", Verify: "KITE-4821", State: api.RequestRejected, Name: "box", Source: "100.64.0.7"}

	ta := newTestApp(t, f)
	if code := ta.run("machine", "requests"); code != 0 {
		t.Fatalf("requests: %d %s", code, ta.errb.String())
	}
	for _, want := range []string{"VERIFY", "KITE-4821", "box", "darwin/arm64", "4 cpu / 8GiB", "mac", "100.64.0.7", "3m"} {
		if !strings.Contains(ta.out.String(), want) {
			t.Errorf("requests lacks %q:\n%s", want, ta.out.String())
		}
	}
	if code := ta.run("machine", "approve", "KITE-4821", "--name", "studio", "--cpus", "3", "--jobs", "1", "--label", "gpu,arm"); code != 0 {
		t.Fatalf("approve: %d %s", code, ta.errb.String())
	}
	call := f.CallsOf("machines.approve")[0]
	var req api.ApproveRequest
	json.Unmarshal(call.Body, &req)
	if call.Path["code"] != "KITE-4821" || req.Name != "studio" || req.Budget.CPUs != 3 || req.Budget.Memory != "" || req.Budget.Jobs == nil || *req.Budget.Jobs != 1 || strings.Join(req.Labels, ",") != "gpu,arm" {
		t.Fatalf("approve call: %+v %+v", call, req)
	}
	if !strings.Contains(ta.out.String(), `Approved KITE-4821: "studio" (3 cpu / 8GiB / 1 job) joins at its next poll.`) {
		t.Fatalf("approve output: %s", ta.out.String())
	}
	if code := ta.run("machine", "reject", "jr_1"); code != 0 || f.CallsOf("machines.reject")[0].Path["ref"] != "jr_1" ||
		!strings.Contains(ta.out.String(), "Rejected KITE-4821 (box from 100.64.0.7).") {
		t.Fatalf("reject: %d %s", code, ta.out.String())
	}
	if code := ta.run("machine", "approve", "KITE-4821", "--jobs", "0"); code != 0 || string(f.CallsOf("machines.approve")[1].Body) != `{"budget":{"jobs":0}}` {
		t.Fatalf("approve unlimited: %d %s", code, ta.errb.String())
	}
	if code := ta.run("machine", "approve", "KITE-4821", "--jobs", "-1"); code != ExitUsage {
		t.Fatalf("negative jobs: %d", code)
	}
	if code := ta.run("machine", "approve"); code != ExitUsage {
		t.Fatalf("approve without a code: %d", code)
	}
	f.Canned["machines.reject_source"] = []api.MachineRequest{{Verify: "KITE-4821", Name: "box", Source: "100.64.0.7"}, {Verify: "MOSS-0001", Name: "box2", Source: "100.64.0.7"}}
	if code := ta.run("machine", "reject", "--source", "100.64.0.7"); code != 0 || !strings.Contains(ta.out.String(), "Rejected MOSS-0001 (box2 from 100.64.0.7).") {
		t.Fatalf("reject --source: %d %s", code, ta.out.String())
	}
	var rs api.RejectSourceRequest
	json.Unmarshal(f.CallsOf("machines.reject_source")[0].Body, &rs)
	if rs.Source != "100.64.0.7" {
		t.Fatalf("reject_source body: %+v", rs)
	}
	for _, args := range [][]string{{"reject"}, {"reject", "KITE-4821", "--source", "100.64.0.7"}, {"reject", "a", "b"}} {
		if code := ta.run(append([]string{"machine"}, args...)...); code != ExitUsage {
			t.Fatalf("%v: %d", args, code)
		}
	}
}

func TestMachineJoinSkipIfJoinedAndDockerHost(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	// The record carries a budget set on the server: the config takes the machine's own.
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box", Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		BudgetOverride: &api.Budget{CPUs: 1, Memory: "1GiB"}, MachineBudget: &api.Budget{CPUs: 7, Memory: "4GiB"}}, Token: "t"}
	ta := newTestApp(t, nil)
	sock := "unix:///run/user/1000/podman/podman.sock"
	if code := ta.run("machine", "join", "--server", f.URL+"/", "--code", "c", "--memory", "4GiB", "--docker-host", sock, "--skip-if-joined"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	cfgPath := ta.Env.AgentConfigPath()
	first, err := agent.LoadConfig(cfgPath)
	if err != nil || first.DockerHost != sock || first.Token != "t" || first.InstallID == "" || first.Budget != (api.Budget{CPUs: 7, Memory: "4GiB"}) {
		t.Fatalf("config %+v %v", first, err)
	}
	// The service is installed (and restarted) first, then the helper image is pulled.
	if n := len(ta.commands()); len(ta.pullsAt) != 1 || ta.pullsAt[0] != n || !strings.Contains(strings.Join(ta.commands(), "|"), "systemctl --user restart pitlane-agent.service") {
		t.Fatalf("order: pulls at %v of %q", ta.pullsAt, ta.commands())
	}

	// Again, with the server under another URL form: the token is accepted, so nothing joins,
	// the given options are applied, and the service is installed and restarted again.
	f.Token = "t"
	other := strings.Replace(f.URL, "127.0.0.1", "localhost", 1)
	before := len(ta.commands())
	ta.out.b.Reset()
	// The server sets this machine's budget: --cpus changes the machine's own, with a warning.
	f.Canned["machine.self"] = api.Machine{Name: "box", BudgetOverride: &api.Budget{CPUs: 2, Memory: "4GiB"}}
	if code := ta.run("machine", "join", "--server", other, "--code", "c2", "--skip-if-joined", "--cpus", "3", "--label", "gpu", "--helper-image", "registry.example.com/base:v2"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	delete(f.Canned, "machine.self")
	if !strings.Contains(ta.errb.String(), "the server sets this machine's budget (2 cpu / 4GiB), which wins until an admin resets it") {
		t.Fatalf("no override warning: %q", ta.errb.String())
	}
	if n := len(f.CallsOf("machines.join")); n != 1 || len(f.CallsOf("machine.self")) != 1 {
		t.Fatalf("joined %d times", n)
	}
	cfg, _ := agent.ReadConfig(cfgPath)
	if cfg.Server != other || cfg.Token != "t" || cfg.InstallID != first.InstallID || cfg.Budget.CPUs != 3 || cfg.Budget.Memory != "4GiB" ||
		!slices.Equal(cfg.Labels, []string{"gpu"}) || cfg.DockerHost != sock || cfg.HelperImage != "registry.example.com/base:v2" || cfg.WorkDir != "" {
		t.Fatalf("updated config %+v", cfg)
	}
	out := ta.out.String()
	if !strings.Contains(out, "Already joined") || !strings.Contains(out, "Updated in the agent config: server, cpus, helper-image, label.") {
		t.Fatalf("out %q", out)
	}
	if cmds := strings.Join(ta.commands()[before:], "|"); !strings.Contains(cmds, "systemctl --user restart pitlane-agent.service") {
		t.Fatalf("not restarted: %q", cmds)
	}
	if ta.pulls[len(ta.pulls)-1] != "registry.example.com/base:v2" {
		t.Fatalf("pulls %q", ta.pulls)
	}

	for _, limit := range []int{2, 0} {
		if code := ta.run("machine", "join", "--server", other, "--skip-if-joined", "--jobs", fmt.Sprint(limit)); code != 0 {
			t.Fatalf("update jobs: %d %s", code, ta.errb.String())
		}
		if updated, err := agent.ReadConfig(cfgPath); err != nil || updated.Budget.Jobs != limit || updated.Budget.CPUs != 3 {
			t.Fatalf("updated budget: %+v %v", updated, err)
		}
	}
	// An option the agent cannot run with is refused before anything is written.
	saved, _ := os.ReadFile(cfgPath)
	if code := ta.run("machine", "join", "--server", other, "--code", "c2", "--skip-if-joined", "--cpus", "0"); code != ExitUsage {
		t.Fatalf("--cpus 0: exit %d", code)
	}
	if now, _ := os.ReadFile(cfgPath); string(now) != string(saved) {
		t.Fatal("an invalid option was written")
	}

	// The server cannot be reached: fail, config untouched.
	down := clienttest.New()
	downURL := down.URL
	down.Close()
	if code := ta.run("machine", "join", "--server", downURL, "--code", "c3", "--skip-if-joined", "--cpus", "1"); code != ExitUsage {
		t.Fatalf("server down: exit %d", code)
	}
	if now, _ := os.ReadFile(cfgPath); string(now) != string(saved) {
		t.Fatal("the config changed although the token could not be checked")
	}

	// The server no longer accepts the token (removed machine, other server): a real join
	// with the code, keeping the install id.
	f.Token = "someone-else"
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box"}, Token: "t2"}
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c4", "--memory", "4GiB", "--skip-if-joined"); code != 0 {
		t.Fatalf("rejoin: exit %d: %s", code, ta.errb.String())
	}
	cfg, _ = agent.ReadConfig(cfgPath)
	if len(f.CallsOf("machines.join")) != 2 || cfg.Token != "t2" || cfg.InstallID != first.InstallID || cfg.Server != f.URL {
		t.Fatalf("rejoin: %d joins, config %+v", len(f.CallsOf("machines.join")), cfg)
	}

	// The token is still accepted, but the server no longer has its machine (machine.self:
	// not_found): join again with the code instead of failing on every re-run.
	f.Token = "t2"
	f.Errors["machine.self"] = &api.Error{Code: api.CodeNotFound, Message: "machine box is not on the server"}
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box"}, Token: "t3"}
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c5", "--memory", "4GiB", "--skip-if-joined"); code != 0 {
		t.Fatalf("rejoin after not_found: exit %d: %s", code, ta.errb.String())
	}
	cfg, _ = agent.ReadConfig(cfgPath)
	if len(f.CallsOf("machines.join")) != 3 || cfg.Token != "t3" || cfg.InstallID != first.InstallID {
		t.Fatalf("rejoin after not_found: %d joins, config %+v", len(f.CallsOf("machines.join")), cfg)
	}
	delete(f.Errors, "machine.self")

	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--docker-host", "/var/run/docker.sock"); code != ExitUsage {
		t.Fatalf("a docker host without scheme: %d", code)
	}
}

func TestDoctorOnAMachineOnly(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	ta := newTestApp(t, nil)
	// A tcp docker_host is not probed, so the runtime check passes and the helper check runs.
	(&agent.Config{Name: "box", Server: f.URL, DockerHost: "tcp://127.0.0.1:1"}).Save(ta.Env.AgentConfigPath())
	if code := ta.run("doctor"); code != 0 {
		t.Fatalf("doctor on a machine without a login: %d\n%s", code, ta.out.String())
	}
	out := ta.out.String()
	if !strings.Contains(out, "ok   server: "+f.URL+" is reachable") || !strings.Contains(out, "ok   helper image: "+agent.DefaultHelperImage()+" present") || strings.Contains(out, "FAIL config") {
		t.Fatalf("doctor:\n%s", out)
	}
	// On Linux, no cgroup_parent is a warning (not a failure); with one, it is named.
	if !strings.Contains(out, "warn memory cap: no cgroup_parent") || !strings.Contains(out, "next: create a slice with MemoryMax") {
		t.Fatalf("doctor, no cgroup_parent:\n%s", out)
	}
	(&agent.Config{Name: "box", Server: f.URL, DockerHost: "tcp://127.0.0.1:1", CgroupParent: "pitlane.slice"}).Save(ta.Env.AgentConfigPath())
	ta.out.b.Reset()
	if code := ta.run("doctor"); code != 0 || !strings.Contains(ta.out.String(), "ok   memory cap: containers run under cgroup pitlane.slice") {
		t.Fatalf("doctor, cgroup_parent: %d\n%s", code, ta.out.String())
	}
	ta.GOOS = "darwin"
	ta.out.b.Reset()
	if ta.run("doctor"); strings.Contains(ta.out.String(), "memory cap") {
		t.Fatalf("doctor on macOS: the VM's memory is the cap\n%s", ta.out.String())
	}
	ta.GOOS = "linux"
	// Doctor never gets the image: a missing one is checked against the server's downloads.
	ta.out.b.Reset()
	ta.imageMissing = true
	if code := ta.run("doctor"); code != 0 || !strings.Contains(ta.out.String(), "ok   helper image: "+agent.DefaultHelperImage()+" not loaded yet; the server serves it") {
		t.Fatalf("doctor, image not loaded: %d\n%s", code, ta.out.String())
	}
	ta.out.b.Reset()
	ta.registryErr = errors.New("the server does not serve pitlane-base-linux-amd64.tar (404 Not Found)")
	if code := ta.run("doctor"); code != ExitFailed || !strings.Contains(ta.out.String(), "FAIL helper image") || !strings.Contains(ta.out.String(), "pitlane release fetch") ||
		strings.Contains(ta.out.String(), "docker login") || strings.Contains(ta.out.String(), "ghcr") {
		t.Fatalf("doctor without the base image on the server: %d\n%s", code, ta.out.String())
	}
	if len(ta.pulls) != 0 {
		t.Fatalf("doctor pulled %q", ta.pulls)
	}
	// A budget set on the server is mentioned.
	f.Canned["machine.self"] = api.Machine{Name: "box", BudgetOverride: &api.Budget{CPUs: 2, Memory: "4GiB"}}
	ta.out.b.Reset()
	ta.registryErr = nil
	if ta.run("doctor"); !strings.Contains(ta.out.String(), "ok   budget: set on the server: 2 cpu / 4GiB") {
		t.Fatalf("doctor, budget set on the server:\n%s", ta.out.String())
	}
	delete(f.Canned, "machine.self")
	// A dead token (machine removed on the server): re-run the installer with a new code.
	ta.out.b.Reset()
	ta.imageMissing = false
	f.Token = "not-the-agent-token"
	if code := ta.run("doctor"); code != ExitFailed || !strings.Contains(ta.out.String(), "FAIL machine token") || !strings.Contains(ta.out.String(), "next: re-run the installer with a new invite code") {
		t.Fatalf("doctor, dead token: %d\n%s", code, ta.out.String())
	}
	f.Close()
	ta.out.b.Reset()
	if code := ta.run("doctor"); code != ExitFailed || !strings.Contains(ta.out.String(), "share link") {
		t.Fatalf("doctor, server down: %d\n%s", code, ta.out.String())
	}
}

// The helper image check asks the runtime whose socket answered the runtime check.
func TestDoctorHelperCheckUsesFoundSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "OK") })}
	go srv.Serve(ln)
	defer srv.Close()

	ta := newTestApp(t, nil)
	ta.DockerSockets = []string{"/nonexistent/docker.sock", sock}
	(&agent.Config{Name: "box", Server: "http://127.0.0.1:1"}).Save(ta.Env.AgentConfigPath())
	ta.run("doctor")
	if !strings.Contains(ta.out.String(), "ok   container runtime: socket "+sock+" answers") || len(ta.imageHosts) != 1 || ta.imageHosts[0] != "unix://"+sock {
		t.Fatalf("hosts %q\n%s", ta.imageHosts, ta.out.String())
	}
}

// fakeRelease returns a System func that plays `gh release download` by writing the given files
// into its --dir.
func fakeRelease(t *testing.T, ta *testApp, files map[string]string) {
	t.Helper()
	ta.LookPath = func(name string) (string, error) {
		if name == "gh" {
			return "/usr/bin/gh", nil
		}
		return "", errors.New("not found")
	}
	ta.System = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		ta.mu.Lock()
		ta.system = append(ta.system, append([]string{name}, args...))
		ta.mu.Unlock()
		if name != "gh" {
			return nil, errors.New("unexpected " + name)
		}
		if len(args) > 1 && args[0] == "release" && args[1] == "view" {
			return []byte("v9.9.9\n"), nil // the latest release
		}
		dir := ""
		for i, a := range args {
			if a == "--dir" {
				dir = args[i+1]
			}
		}
		for n, content := range files {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(content), 0o600); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
}

// releaseKey is a throwaway ed25519 key made with the real ssh-keygen, standing in for the
// release signing key.
type releaseKey struct {
	t        *testing.T
	key, pub string
}

func newReleaseKey(t *testing.T) releaseKey {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found")
	}
	key := filepath.Join(t.TempDir(), "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, _ := os.ReadFile(key + ".pub")
	return releaseKey{t: t, key: key, pub: strings.TrimSpace(string(pub))}
}

func (k releaseKey) sign(content string) string {
	k.t.Helper()
	f := filepath.Join(k.t.TempDir(), "SHA256SUMS")
	os.WriteFile(f, []byte(content), 0o644)
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", k.key, "-n", build.ReleaseNamespace, f).CombinedOutput(); err != nil {
		k.t.Fatalf("ssh-keygen -Y sign: %v: %s", err, out)
	}
	sig, _ := os.ReadFile(f + ".sig")
	return string(sig)
}

// releaseFiles are the files of a release signed with k; corrupt names a file that is changed
// after signing, and without names files the release does not have (no line in SHA256SUMS).
func releaseFiles(k releaseKey, corrupt string, without ...string) map[string]string {
	return releaseFilesOf(k, "", corrupt, without...)
}

// releaseFilesOf is releaseFiles whose contents name version, so releases differ.
func releaseFilesOf(k releaseKey, version, corrupt string, without ...string) map[string]string {
	files := map[string]string{}
	var sums strings.Builder
	for _, n := range api.DownloadFiles {
		if n == "SHA256SUMS" || n == "SHA256SUMS.sig" || slices.Contains(without, n) {
			continue
		}
		files[n] = strings.TrimSpace("binary " + n + " " + version)
		sum := sha256.Sum256([]byte(files[n]))
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), n)
		if n == corrupt {
			files[n] = "tampered"
		}
	}
	files["SHA256SUMS"] = sums.String()
	files["SHA256SUMS.sig"] = k.sign(sums.String())
	if corrupt == "SHA256SUMS" {
		files["SHA256SUMS"] = strings.Replace(sums.String(), "install.sh", "install.sh.evil", 1)
	}
	return files
}

func TestReleaseFetch(t *testing.T) {
	ta := newTestApp(t, nil)
	dir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(cfgPath, []byte("data_dir: "+dir+"\nrelease_repo: example-org/pitlane\n"), 0o644)

	if code := ta.run("release", "fetch", "--config", cfgPath); code != ExitUsage || !strings.Contains(ta.errb.String(), "gh") {
		t.Fatalf("without gh: %d %s", code, ta.errb.String())
	}

	k := newReleaseKey(t)
	ta.ReleaseKey = k.pub
	fakeRelease(t, ta, releaseFiles(k, ""))
	if code := ta.run("release", "fetch", "--config", cfgPath, "--version", "v1.2.3"); code != 0 {
		t.Fatalf("fetch: %s", ta.errb.String())
	}
	gh := ta.commands()[0]
	if !strings.HasPrefix(gh, "gh release download v1.2.3 --repo example-org/pitlane --dir ") || !strings.Contains(gh, "--pattern pitlane-linux-arm64") || !strings.Contains(gh, "--pattern install.sh") || !strings.HasSuffix(gh, "--pattern SHA256SUMS") || !strings.Contains(gh, "--pattern SHA256SUMS.sig") {
		t.Fatalf("gh call %q", gh)
	}
	dl := server.DefaultDownloadsDir(dir)
	ents, _ := os.ReadDir(dl)
	if len(ents) != len(api.DownloadFiles)+2 { // and VERSION, and the release's own directory v1.2.3/
		t.Fatalf("downloads dir: %v", ents)
	}
	if v, _ := os.ReadFile(filepath.Join(dl, api.VersionFile)); string(v) != "v1.2.3\n" {
		t.Fatalf("VERSION: %q", v)
	}
	for _, n := range api.DownloadFiles {
		st, err := os.Stat(filepath.Join(dl, n))
		if err != nil || st.Mode().Perm() != 0o644 {
			t.Fatalf("%s: %v %v", n, err, st)
		}
	}

	// A release without the macOS app (before it existed) is fetched all the same; the app of
	// the earlier fetch goes, since the new SHA256SUMS does not vouch for it.
	old := newTestApp(t, nil)
	old.ReleaseKey = k.pub
	fakeRelease(t, old, releaseFiles(k, "", api.MacAppFile))
	if code := old.run("release", "fetch", "--config", cfgPath, "--version", "v1.0.0"); code != 0 {
		t.Fatalf("fetch of a release without the app: %s", old.errb.String())
	}
	if !strings.Contains(old.out.String(), "Not in this release (optional): "+api.MacAppFile) {
		t.Fatalf("output: %s", old.out.String())
	}
	if _, err := os.Stat(filepath.Join(dl, api.MacAppFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a stale %s stayed: %v", api.MacAppFile, err)
	}
	if ents, _ := os.ReadDir(dl); len(ents) != len(api.DownloadFiles)+2 { // no app; VERSION, v1.2.3/ and v1.0.0/
		t.Fatalf("downloads dir: %v", ents)
	}
	if _, err := os.Stat(filepath.Join(dl, "v1.0.0", api.MacAppFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the release without the app has one in its directory: %v", err)
	}
	// Without --version: the latest release, by its tag.
	latest := newTestApp(t, nil)
	latest.ReleaseKey = k.pub
	fakeRelease(t, latest, releaseFiles(k, ""))
	if code := latest.run("release", "fetch", "--config", cfgPath); code != 0 {
		t.Fatalf("fetch of the latest release: %s", latest.errb.String())
	}
	if cmds := latest.commands(); len(cmds) != 2 || !strings.HasPrefix(cmds[1], "gh release download v9.9.9 ") {
		t.Fatalf("gh calls %q", cmds)
	}
	if v, _ := os.ReadFile(filepath.Join(dl, api.VersionFile)); string(v) != "v9.9.9\n" {
		t.Fatalf("VERSION: %q", v)
	}
	// Not optional: a release without a binary is refused.
	noBin := newTestApp(t, nil)
	noBin.ReleaseKey = k.pub
	fakeRelease(t, noBin, releaseFiles(k, "", "pitlane-linux-amd64"))
	if code := noBin.run("release", "fetch", "--config", cfgPath, "--dir", t.TempDir()); code != ExitUsage || !strings.Contains(noBin.errb.String(), "pitlane-linux-amd64") {
		t.Fatalf("a release without a binary: %d %s", code, noBin.errb.String())
	}

	// A tampered file, a tampered or unsigned SHA256SUMS, or a signature by another key is
	// refused, and nothing is moved.
	other := t.TempDir()
	unsigned := releaseFiles(k, "")
	delete(unsigned, "SHA256SUMS.sig")
	shortSums := releaseFiles(k, "")
	shortSums["SHA256SUMS"] = strings.Join(strings.Split(shortSums["SHA256SUMS"], "\n")[1:], "\n")
	shortSums["SHA256SUMS.sig"] = k.sign(shortSums["SHA256SUMS"])
	for name, tc := range map[string]struct {
		files map[string]string
		key   string
		want  string
	}{
		"binary":          {releaseFiles(k, "pitlane-darwin-arm64"), k.pub, "checksum mismatch for pitlane-darwin-arm64"},
		"installer":       {releaseFiles(k, "install.sh"), k.pub, "checksum mismatch for install.sh"},
		"mac app":         {releaseFiles(k, api.MacAppFile), k.pub, "checksum mismatch for " + api.MacAppFile},
		"sums":            {releaseFiles(k, "SHA256SUMS"), k.pub, "does not match the signed file"},
		"unsigned":        {unsigned, k.pub, "no SHA256SUMS.sig"},
		"other key":       {releaseFiles(newReleaseKey(t), ""), k.pub, "made with another key"},
		"built-in key":    {releaseFiles(k, ""), "", "made with another key"},
		"signed, no line": {shortSums, k.pub, "no line for"},
	} {
		bad := newTestApp(t, nil)
		bad.ReleaseKey = tc.key
		fakeRelease(t, bad, tc.files)
		if code := bad.run("release", "fetch", "--config", cfgPath, "--dir", other); code != ExitUsage || !strings.Contains(bad.errb.String(), tc.want) {
			t.Fatalf("%s: %d %s", name, code, bad.errb.String())
		}
		if ents, _ := os.ReadDir(other); len(ents) != 0 {
			t.Fatalf("%s: a failed fetch left %v", name, ents)
		}
	}
	// No repository known anywhere.
	none := newTestApp(t, nil)
	plain := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(plain, []byte("data_dir: "+dir+"\n"), 0o644)
	if code := none.run("release", "fetch", "--config", plain); code != ExitUsage || !strings.Contains(none.errb.String(), "--repo") {
		t.Fatalf("no repo: %d %s", code, none.errb.String())
	}
}

// release fetch keeps the releases before the one it installs in downloads_dir/<version>/ (also
// the one a downloads dir from before kept releases has only in the dir itself), so machines not
// yet upgraded still get their own base image, and removes all but the newest release_keep.
func TestReleaseFetchKeepsReleases(t *testing.T) {
	k := newReleaseKey(t)
	dir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(cfgPath, []byte("data_dir: "+dir+"\nrelease_repo: example-org/pitlane\n"), 0o644)
	dl := server.DefaultDownloadsDir(dir)
	fetch := func(version string, args ...string) *testApp {
		t.Helper()
		ta := newTestApp(t, nil)
		ta.ReleaseKey = k.pub
		fakeRelease(t, ta, releaseFilesOf(k, version, ""))
		if code := ta.run(append([]string{"release", "fetch", "--config", cfgPath, "--version", version}, args...)...); code != 0 {
			t.Fatalf("fetch %s: %s", version, ta.errb.String())
		}
		return ta
	}
	base := api.BaseImageFile("linux/arm64")
	content := func(p string) string {
		b, _ := os.ReadFile(p)
		return string(b)
	}
	kept := func(want ...string) {
		t.Helper()
		if got := keptReleases(dl); !slices.Equal(got, want) {
			t.Fatalf("kept releases %v, want %v", got, want)
		}
		for _, v := range want {
			if c := content(filepath.Join(dl, v, base)); c != "binary "+base+" "+v {
				t.Fatalf("%s/%s: %q", v, base, c)
			}
		}
	}
	current := func(v string) {
		t.Helper()
		if c := content(filepath.Join(dl, api.VersionFile)); c != v+"\n" {
			t.Fatalf("VERSION %q, want %s", c, v)
		}
		for _, n := range api.DownloadFiles {
			top, _ := os.Stat(filepath.Join(dl, n))
			own, _ := os.Stat(filepath.Join(dl, v, n))
			if top == nil || own == nil || !os.SameFile(top, own) || top.Mode().Perm() != 0o644 {
				t.Fatalf("%s is not %s's file: %v %v", n, v, top, own)
			}
		}
	}

	// A downloads dir as release fetch left it before: v1.0.0's files in the dir itself.
	os.MkdirAll(dl, 0o755)
	for n, c := range releaseFilesOf(k, "v1.0.0", "") {
		os.WriteFile(filepath.Join(dl, n), []byte(c), 0o644)
	}
	os.WriteFile(filepath.Join(dl, api.VersionFile), []byte("v1.0.0\n"), 0o644)
	fetch("v1.1.0")
	kept("v1.1.0", "v1.0.0")
	current("v1.1.0")
	if c := content(filepath.Join(dl, "v1.0.0", "SHA256SUMS")); !strings.Contains(c, "  "+base) {
		t.Fatalf("v1.0.0 lost its SHA256SUMS: %q", c)
	}

	// Default: the newest 3, the current one always.
	fetch("v1.2.0")
	ta := fetch("v1.3.0")
	kept("v1.3.0", "v1.2.0", "v1.1.0")
	current("v1.3.0")
	if out := ta.out.String(); !strings.Contains(out, "Releases kept for machines not yet upgraded: v1.3.0, v1.2.0, v1.1.0.") || !strings.Contains(out, "Removed older releases: v1.0.0.") {
		t.Fatalf("output: %s", out)
	}
	// serve.yaml release_keep. The release the server runs is never removed: here several
	// fetches without a restart, the server (this binary) still on v1.1.0.
	os.WriteFile(cfgPath, []byte("data_dir: "+dir+"\nrelease_repo: example-org/pitlane\nrelease_keep: 2\n"), 0o644)
	oldVersion := Version
	Version = "v1.1.0"
	fetch("v1.4.0")
	Version = oldVersion
	kept("v1.4.0", "v1.3.0", "v1.1.0")
	current("v1.4.0")
	// An older release fetched again becomes current; the one current until then stays.
	fetch("v1.3.0")
	kept("v1.4.0", "v1.3.0")
	current("v1.3.0")
	// The same release again replaces its files.
	fetch("v1.3.0")
	kept("v1.4.0", "v1.3.0")
	current("v1.3.0")
	// Fewer than 2 (the current release and the one before it) is refused.
	one := newTestApp(t, nil)
	one.ReleaseKey = k.pub
	fakeRelease(t, one, releaseFilesOf(k, "v1.5.0", ""))
	if code := one.run("release", "fetch", "--config", cfgPath, "--version", "v1.5.0", "--keep", "1"); code != ExitUsage || !strings.Contains(one.errb.String(), "at least 2") {
		t.Fatalf("--keep 1: %d %s", code, one.errb.String())
	}
	kept("v1.4.0", "v1.3.0")
	if ents, _ := os.ReadDir(dl); len(ents) != len(api.DownloadFiles)+3 {
		t.Fatalf("left behind: %v", ents)
	}
}

func TestUpgrade(t *testing.T) {
	ta := newTestApp(t, nil)
	dir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(cfgPath, []byte("data_dir: "+dir+"\nrelease_repo: example-org/pitlane\n"), 0o644)
	k := newReleaseKey(t)
	ta.ReleaseKey = k.pub
	fakeRelease(t, ta, releaseFiles(k, ""))
	gh := ta.System
	restarted := false
	ta.System = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemctl" && args[0] == "is-active":
			return nil, nil
		case name == "systemctl" && args[0] == "restart":
			restarted = true
			return nil, nil
		case len(args) == 1 && args[0] == "version": // the new binary, before it is put in place
			b, _ := os.ReadFile(name)
			return []byte("pitlane v1.2.3 " + string(b)), nil
		}
		return gh(ctx, name, args...)
	}
	bin := filepath.Join(t.TempDir(), "pitlane")
	os.WriteFile(bin, []byte("old"), 0o755)
	if code := ta.run("upgrade", "--config", cfgPath, "--version", "v1.2.3", "--install-to", bin); code != 0 {
		t.Fatalf("upgrade: %d %s", code, ta.errb.String())
	}
	want := "binary " + api.BinaryFile(runtime.GOOS, runtime.GOARCH)
	if b, _ := os.ReadFile(bin); string(b) != want || !restarted {
		t.Fatalf("binary %q, restarted %v", b, restarted)
	}
	if ents, _ := os.ReadDir(filepath.Dir(bin)); len(ents) != 1 {
		t.Fatalf("left behind: %v", ents)
	}
	if !strings.Contains(ta.out.String(), "one at a time") {
		t.Fatalf("output: %s", ta.out.String())
	}

	// A binary that is not the release's version is not installed.
	wrong := newTestApp(t, nil)
	wrong.ReleaseKey = k.pub
	fakeRelease(t, wrong, releaseFiles(k, ""))
	wgh := wrong.System
	wrong.System = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "version" {
			return []byte("pitlane v1.0.0 linux/amd64"), nil
		}
		return wgh(ctx, name, args...)
	}
	os.WriteFile(bin, []byte("old"), 0o755)
	if code := wrong.run("upgrade", "--config", cfgPath, "--version", "v1.2.3", "--install-to", bin); code == 0 || !strings.Contains(wrong.errb.String(), "not v1.2.3") {
		t.Fatalf("wrong version: %d %s", code, wrong.errb.String())
	}
	if b, _ := os.ReadFile(bin); string(b) != "old" {
		t.Fatalf("binary replaced: %q", b)
	}
}

// A server with a self-signed certificate: join trusts it only with the invite's pin, keeps the
// pin in the agent config, and a re-run with another server (and pin) moves the agent there.
func TestMachineJoinPinned(t *testing.T) {
	f := clienttest.NewTLS()
	defer f.Close()
	f.Canned["machines.join"] = api.JoinResult{Machine: api.Machine{Name: "box", Budget: api.Budget{CPUs: 2, Memory: "4GiB"}}, Token: "t"}
	pin := tlspin.Of(f.Certificate())
	ta := newTestApp(t, nil)
	// Without the pin, the self-signed certificate is refused and nothing is written.
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service"); code == 0 {
		t.Fatal("joined a self-signed server without a pin")
	}
	if _, err := os.Stat(ta.Env.AgentConfigPath()); err == nil {
		t.Fatal("agent config written after a refused certificate")
	}
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--pin", "sha256//nope", "--no-service"); code != ExitUsage || !strings.Contains(ta.errb.String(), "sha256//") {
		t.Fatalf("malformed pin: %d %s", code, ta.errb.String())
	}
	// A wrong (well-formed) pin: refused.
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service", "--pin", tlspin.OfSPKI(der)); code == 0 {
		t.Fatal("joined with another key's pin")
	}
	// (httptest's TLS servers share one certificate, so this one has the same pin.)
	other := clienttest.NewTLS()
	defer other.Close()
	ta.env["PITLANE_SERVER_PIN"] = pin
	if code := ta.run("machine", "join", "--server", f.URL, "--code", "c", "--memory", "4GiB", "--no-service"); code != 0 {
		t.Fatalf("join with PITLANE_SERVER_PIN: %d %s", code, ta.errb.String())
	}
	delete(ta.env, "PITLANE_SERVER_PIN")
	cfg, err := agent.LoadConfig(ta.Env.AgentConfigPath())
	if err != nil || cfg.ServerPin != pin || cfg.Server != f.URL {
		t.Fatalf("agent config %+v %v", cfg, err)
	}
	// The CLI on the machine trusts what its agent trusts.
	ta.env["PITLANE_SERVER"], ta.env["PITLANE_TOKEN"] = f.URL, "t"
	if code := ta.run("machines"); code != 0 {
		t.Fatalf("machines with the agent's pin: %d %s", code, ta.errb.String())
	}
	delete(ta.env, "PITLANE_SERVER")
	delete(ta.env, "PITLANE_TOKEN")

	// Re-run with no pin for the same server: the agent's pin still holds.
	f.Token = "t"
	if code := ta.run("machine", "join", "--server", f.URL, "--skip-if-joined", "--no-service"); code != 0 || !strings.Contains(ta.out.String(), "Already joined") {
		t.Fatalf("re-run: %d %s", code, ta.errb.String())
	}
	// Moving to another server: its own pin, and the token must still be accepted there.
	other.Token = "t"
	other.Canned["machine.self"] = api.Machine{Name: "box"}
	ta.out.b.Reset()
	if code := ta.run("machine", "join", "--server", other.URL, "--pin", tlspin.Of(other.Certificate()), "--skip-if-joined", "--no-service"); code != 0 {
		t.Fatalf("move: %d %s", code, ta.errb.String())
	}
	cfg, _ = agent.LoadConfig(ta.Env.AgentConfigPath())
	if cfg.Server != other.URL || cfg.ServerPin != tlspin.Of(other.Certificate()) || !strings.Contains(ta.out.String(), "Updated in the agent config: server") {
		t.Fatalf("moved config %+v; out %s", cfg, ta.out.String())
	}
}
