package cloud

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

const gib = 1 << 30

var t0 = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

func testSizes() []Size {
	return []Size{
		{Name: "s2", CPUs: 2, Mem: 6 * gib, CostPerHour: 0.07},
		{Name: "s4", CPUs: 4, Mem: 14 * gib, CostPerHour: 0.13},
		{Name: "s8", CPUs: 8, Mem: 30 * gib, CostPerHour: 0.25},
	}
}

func input(queue ...Need) Input {
	pol, _ := ParsePolicy(api.CloudConfig{MaxWorkers: 3})
	pp, _ := ParseProvider(api.CloudProvider{Name: "ubi"}, testSizes(), pol.MaxWorkers)
	return Input{Now: t0, Policy: pol, Providers: []ProviderPolicy{pp}, Queue: queue}
}

// job is an overflow job: the org's own machines are not predicted to start it within the hour.
func job(id string, cpus float64, memGiB int64) Need {
	return Need{ID: id, CPUs: cpus, Mem: memGiB * gib, Overflow: true}
}

func sizesOf(p Plan) []string {
	var out []string
	for _, s := range p.Start {
		out = append(out, s.Size.Name)
	}
	return out
}

// Jobs are packed onto as few workers as fit, each the smallest size that holds its jobs.
func TestDecidePacksAndRightSizes(t *testing.T) {
	in := input(job("a", 2, 4), job("b", 1, 2), job("c", 1, 2))
	p := Decide(in)
	if got := strings.Join(sizesOf(p), ","); got != "s4" {
		t.Fatalf("one s4 for 4 cpus / 8GiB: got %q (%s)", got, p.Why)
	}
	if len(p.Start[0].Jobs) != 3 {
		t.Fatalf("all three packed: %+v", p.Start)
	}
	// One small job: the smallest size.
	if got := strings.Join(sizesOf(Decide(input(job("a", 1, 1)))), ","); got != "s2" {
		t.Fatalf("smallest for a small job: %q", got)
	}
	// More than the largest holds: a second worker, right-sized too.
	in = input(job("a", 6, 20), job("b", 4, 8))
	if got := strings.Join(sizesOf(Decide(in)), ","); got != "s8,s4" {
		t.Fatalf("two workers: %q", got)
	}
}

// Only overflow jobs count: one the org's own machines are predicted to start before it has
// waited scale_up_when_wait_exceeds starts no worker, however many wait. No scale-up within
// cooldown either.
func TestDecideOverflowAndCooldown(t *testing.T) {
	var soon []Need
	for i := range 10 {
		n := job(string(rune('a'+i)), 1, 1)
		n.Overflow = false
		soon = append(soon, n)
	}
	if p := Decide(input(soon...)); len(p.Start) != 0 || !strings.Contains(p.Why, "before they have waited scale_up_when_wait_exceeds (1h0m0s)") {
		t.Fatalf("jobs the org's machines start within the hour started a worker: %+v", p)
	}
	if p := Decide(input(append(soon, job("z", 1, 1))...)); len(p.Start) != 1 || len(p.Start[0].Jobs) != 1 {
		t.Fatalf("the one overflow job: %+v", p)
	}
	in := input(job("a", 1, 1))
	in.LastScale = t0.Add(-time.Minute)
	if p := Decide(in); len(p.Start) != 0 || !strings.Contains(p.Why, "cooldown") {
		t.Fatalf("scaled up within cooldown: %+v", p)
	}
	in.LastScale = t0.Add(-DefaultCooldown)
	if p := Decide(in); len(p.Start) != 1 {
		t.Fatalf("cooldown over: %s", p.Why)
	}
}

// Workers that are starting or have room take demand before a new one starts; caps hold.
func TestDecideUsesRoomAndCaps(t *testing.T) {
	in := input(job("a", 2, 4))
	in.Workers = []LiveWorker{{Name: "w1", Provider: "ubi", State: api.WorkerStarting, CPUs: 4, Mem: 14 * gib, Labels: []string{"cloud", "ubi"}, Created: t0}}
	if p := Decide(in); len(p.Start) != 0 {
		t.Fatalf("started another worker while one boots with room: %+v", p)
	}
	in = input(job("a", 2, 4), job("b", 8, 28))
	in.Policy.MaxWorkers = 1
	p := Decide(in)
	if len(p.Start) != 1 || p.Start[0].Size.Name != "s8" || !strings.Contains(p.Why, "left for later") {
		t.Fatalf("max_workers 1: %+v", p)
	}
	in.Workers = []LiveWorker{{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Jobs: 1, Created: t0}}
	if p := Decide(in); len(p.Start) != 0 || !strings.Contains(p.Why, "max_workers") {
		t.Fatalf("past max_workers: %+v", p)
	}
}

// Labels: only jobs whose requires a provider's workers have count.
func TestDecideLabels(t *testing.T) {
	mac := job("a", 1, 1)
	mac.Requires = []string{"mac"}
	if p := Decide(input(mac)); len(p.Start) != 0 || !strings.Contains(p.Why, "none a cloud worker could run") {
		t.Fatalf("a mac job starts a cloud worker: %+v", p)
	}
	cl := job("b", 1, 1)
	cl.Requires = []string{"cloud"}
	if p := Decide(input(cl)); len(p.Start) != 1 {
		t.Fatalf("a job that requires cloud: %s", p.Why)
	}
	huge := job("c", 64, 200)
	if p := Decide(input(huge)); len(p.Start) != 0 {
		t.Fatalf("a job no size holds: %+v", p)
	}
}

// Providers: by priority, then by the cost of the size the job needs; each under its own cap.
func TestDecideProviderOrder(t *testing.T) {
	in := input(job("a", 1, 1))
	cheap, _ := ParseProvider(api.CloudProvider{Name: "cheap", Sizes: nil}, []Size{{Name: "x", CPUs: 2, Mem: 6 * gib, CostPerHour: 0.01}}, 3)
	in.Providers = append(in.Providers, cheap)
	if p := Decide(in); p.Start[0].Provider != "cheap" {
		t.Fatalf("same priority: the cheaper one: %+v", p.Start)
	}
	in.Providers[1].Priority = 1
	if p := Decide(in); p.Start[0].Provider != "ubi" {
		t.Fatalf("lower priority first: %+v", p.Start)
	}
	in.Providers[0].MaxWorkers = 0
	if p := Decide(in); p.Start[0].Provider != "cheap" {
		t.Fatalf("a provider at its cap is skipped: %+v", p.Start)
	}
}

// A class limit holds per worker: 4 e2e jobs (limit 2) need two workers, each sized for 2,
// not one big one that would only ever run 2; a joined worker at the limit has no room for it.
func TestDecideClassLimit(t *testing.T) {
	var q []Need
	for _, id := range []string{"a", "b", "c", "d"} {
		n := job(id, 1, 1)
		n.Class = "e2e"
		q = append(q, n)
	}
	in := input(q...)
	in.Limits = map[string]int{"e2e": 2}
	p := Decide(in)
	if len(p.Start) != 2 || len(p.Start[0].Jobs) != 2 || len(p.Start[1].Jobs) != 2 {
		t.Fatalf("class limit 2, 4 jobs: %+v", p.Start)
	}
	in.Workers = []LiveWorker{{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0, Jobs: 2, Free: Res{6, 28 * gib}, Classes: map[string]int{"e2e": 2}}}
	in.Queue = q[:1]
	if p := Decide(in); len(p.Start) != 1 {
		t.Fatalf("a worker at its class limit counted as room: %+v", p)
	}
	// A paused class (limit 0) runs nowhere: no worker starts for it, empty or not.
	in.Workers, in.Queue = nil, q
	in.Limits = map[string]int{"e2e": 0}
	if p := Decide(in); len(p.Start) != 0 {
		t.Fatalf("workers started for a paused class: %+v", p.Start)
	}
}

// max_cpus: a worker that would pass it is not asked for; a smaller size that fits is.
func TestDecideMaxCPUs(t *testing.T) {
	in := input(job("a", 6, 1), job("b", 6, 1))
	in.Providers[0].MaxCPUs = 16
	in.Workers = []LiveWorker{{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0, Jobs: 1, Free: Res{0, 0}}}
	p := Decide(in)
	if len(p.Start) != 1 || p.Start[0].Size.CPUs > 8 || len(p.Start[0].Jobs) != 1 {
		t.Fatalf("8 of 16 vCPUs used, two 6-CPU jobs: want one worker of at most 8 vCPUs: %+v", p)
	}
	in.Workers[0].CPUs = 16
	if p := Decide(in); len(p.Start) != 0 || !strings.Contains(p.Why, "max_cpus (16 of 16 vCPUs)") {
		t.Fatalf("at max_cpus: %+v", p)
	}
}

// Scale down: idle past idle_timeout and min_lifetime drains; demand it could take keeps it;
// a drained empty one is deleted; a reclaimed one drains at once.
func TestDecideScaleDown(t *testing.T) {
	w := LiveWorker{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 4, Mem: 14 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0.Add(-time.Hour), IdleSince: t0.Add(-DefaultIdleTimeout), Free: Res{4, 14 * gib}}
	in := input()
	in.Workers = []LiveWorker{w}
	if p := Decide(in); len(p.Drain) != 1 {
		t.Fatalf("idle worker not drained: %+v", p)
	}
	in.Workers[0].IdleSince = t0.Add(-DefaultIdleTimeout / 2)
	if p := Decide(in); len(p.Drain) != 0 {
		t.Fatalf("drained before idle_timeout: %+v", p)
	}
	in.Policy.MinLifetime = 10 * time.Minute
	in.Workers[0].IdleSince, in.Workers[0].Created = t0.Add(-DefaultIdleTimeout), t0.Add(-5*time.Minute)
	if p := Decide(in); len(p.Drain) != 0 {
		t.Fatalf("drained before min_lifetime: %+v", p)
	}
	in.Policy.MinLifetime = 0
	in.Workers[0].Created = t0.Add(-time.Hour)
	in.Queue = []Need{job("a", 1, 1)}
	if p := Decide(in); len(p.Drain) != 0 {
		t.Fatalf("drained while demand waits that it could take: %+v", p)
	}
	in.Workers[0].Free = Res{} // paused: it takes no job, so demand does not keep it
	if p := Decide(in); len(p.Drain) != 1 {
		t.Fatalf("a paused idle worker kept for demand: %+v", p)
	}
	in.Workers[0].Free = w.Free
	// Demand that excludes it (it handed the job back, or failed it) neither keeps it nor fits
	// in its room: it is drained, and a new worker starts for the job.
	ex := job("a", 1, 1)
	ex.Exclude = []string{"w1"}
	in.Queue = []Need{ex}
	if p := Decide(in); len(p.Drain) != 1 || len(p.Start) != 1 {
		t.Fatalf("a worker the job excludes was kept for it: %+v", p)
	}
	in.Queue = nil
	in.Workers[0].State = api.WorkerDraining
	if p := Decide(in); len(p.Delete) != 1 {
		t.Fatalf("drained empty worker not deleted: %+v", p)
	}
	in.Workers[0].Jobs = 1
	if p := Decide(in); len(p.Delete) != 0 {
		t.Fatalf("deleted a worker with a job: %+v", p)
	}
	in.Workers[0].State, in.Workers[0].Ending = api.WorkerJoined, true
	if p := Decide(in); len(p.Drain) != 1 {
		t.Fatalf("reclaimed worker not drained: %+v", p)
	}
}

func TestScripts(t *testing.T) {
	j := Join{Server: "https://p.example.com", Pin: "sha256//abc=", Code: "plj_x'y", Name: "pitlane-abc123-wq", CPUs: 4, Mem: 14 * gib, Labels: []string{"cloud", "ubi"}}
	js := JoinScript(j)
	for _, want := range []string{"PITLANE_JOIN_CODE='plj_x'\\''y' /usr/local/bin/pitlane machine join", "--pin sha256//abc=", "--memory 14GiB", "--label cloud --label ubi", "--cpus 4"} {
		if !strings.Contains(js, want) {
			t.Fatalf("join script lacks %q:\n%s", want, js)
		}
	}
	is := InstallScript(j)
	if !strings.Contains(is, "curl -fsSL -k --pinnedpubkey sha256//abc= https://p.example.com/install.sh | PITLANE_JOIN_CODE=") || !strings.Contains(is, "--yes") {
		t.Fatalf("install script:\n%s", is)
	}
	bs := BakeScript("https://p.example.com", "", "v1.2.3")
	for _, want := range []string{"https://p.example.com/dl/v1.2.3/\"$f\"", "ssh-keygen -Y verify", "sha256sum --ignore-missing -c SHA256SUMS", "docker load", BakeDone, "poweroff"} {
		if !strings.Contains(bs, want) {
			t.Fatalf("bake script lacks %q:\n%s", want, bs)
		}
	}
	for _, s := range []string{js, is, bs} {
		if len(s) > 2000 {
			t.Fatalf("script of %d bytes is past Ubicloud's 2000:\n%s", len(s), s)
		}
	}
}

// A worker whose agent stopped calling in is no room, and is retired after OfflineRetire.
func TestDecideOffline(t *testing.T) {
	in := input(job("a", 1, 1))
	w := LiveWorker{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0.Add(-time.Hour), Free: Res{8, 30 * gib}, IdleSince: t0.Add(-time.Hour), Offline: 3 * time.Minute}
	in.Workers = []LiveWorker{w}
	p := Decide(in)
	if len(p.Start) != 1 {
		t.Fatalf("an offline worker counted as room: %+v", p)
	}
	in.Workers[0].Offline = OfflineRetire
	in.Queue = nil
	if p := Decide(in); len(p.Drain) != 1 || !strings.Contains(p.Drain[0].Reason, "has not called in") {
		t.Fatalf("an offline worker past OfflineRetire is not retired: %+v", p)
	}
}

func TestScrub(t *testing.T) {
	got := Scrub("400 bad init_script: PITLANE_JOIN_CODE=plj_abc-DEF_1 x; Bearer tok123", "tok123")
	if strings.Contains(got, "plj_abc") || strings.Contains(got, "tok123") || !strings.Contains(got, "plj_[redacted]") {
		t.Fatalf("scrubbed: %q", got)
	}
	if long := Scrub(strings.Repeat("é", 1000)); len(long) > MaxErrorText+4 || !strings.HasSuffix(long, "…") {
		t.Fatalf("not bounded: %d bytes", len(long))
	}
}

// A bake's VM counts against the caps and is nothing else: no room for demand, never drained or
// deleted by the plan.
func TestDecideBakeHeld(t *testing.T) {
	bake := LiveWorker{Name: "b", Provider: "ubi", State: api.WorkerStarting, CPUs: 2, Mem: 6 * gib, Created: t0, Bake: true}
	in := input(job("a", 1, 1))
	in.Policy.MaxWorkers = 1
	in.Workers = []LiveWorker{bake}
	p := Decide(in)
	if len(p.Start) != 0 || !strings.Contains(p.Why, "at max_workers (1)") {
		t.Fatalf("the bake took no slot, or gave room: %+v", p)
	}
	// Below the caps it gives no room either: demand starts a worker of its own.
	in.Policy.MaxWorkers = 3
	if p := Decide(in); strings.Join(sizesOf(p), ",") != "s2" {
		t.Fatalf("bake as room: %+v", p)
	}
	// Its vCPUs count against max_cpus.
	in.Providers[0].MaxCPUs = 4
	if p := Decide(input(job("a", 3, 1))); len(p.Start) != 1 {
		t.Fatalf("no start without the bake: %+v", p)
	}
	in.Queue = []Need{job("a", 3, 1)}
	if p := Decide(in); len(p.Start) != 0 {
		t.Fatalf("the bake's vCPUs were not counted: %+v", p)
	}
	// Draining or idle, the plan leaves it to its bake.
	for _, st := range []string{api.WorkerDraining, api.WorkerJoined} {
		b := bake
		b.State, b.IdleSince = st, t0.Add(-time.Hour)
		in := input()
		in.Now = t0.Add(time.Hour)
		in.Workers = []LiveWorker{b}
		if p := Decide(in); len(p.Drain)+len(p.Delete) != 0 {
			t.Fatalf("%s bake removed by the plan: %+v", st, p)
		}
	}
}

func TestWarmVersion(t *testing.T) {
	at := time.Date(2026, 12, 23, 18, 5, 0, 0, time.UTC)
	v := WarmVersion("v0.10.0", "f1c6e7fcdde84a7cfc3a71d7a43b9233cdd0d223", at)
	if v != "v0.10.0-f1c6e7fcdde8-202612231805" || WarmRelease(v) != "v0.10.0" {
		t.Fatalf("%q -> %q", v, WarmRelease(v))
	}
	if r := WarmRelease(WarmVersion("v1.0.0-rc.1+x", "abcdef0123456789", at)); r != "v1.0.0-rc.1-x" {
		t.Fatalf("release with dashes: %q", r)
	}
	for _, bad := range []string{"v0.10.0", "v0.10.0-abc-202612231805", ""} {
		if r := WarmRelease(bad); r != "" || WarmBuiltWith(bad, "v0.10.0") || WarmBuilt(bad) != "" {
			t.Fatalf("%q: %q", bad, r)
		}
	}
	// Built with a release as the server names it: the label's mapped characters match too.
	if !WarmBuiltWith(WarmVersion("v1.0.0-rc.1+x", "abcdef0123456789", at), "v1.0.0-rc.1+x") || WarmBuiltWith(v, "v0.10.1") ||
		WarmBuiltWith(v, "") || WarmBuilt(v) != "202612231805" {
		t.Fatalf("WarmBuiltWith/WarmBuilt of %q", v)
	}
}

// The prepared disk's script joins without the service, runs the agent for one job, removes the
// agent's config and token, the job's volumes and containers, the logs, cloud-init's state and the
// machine id, keeps images and the other volumes, and never traces or prints its join code. It
// fits Ubicloud's 2000 bytes with a long URL, a pin and labels.
func TestWarmScript(t *testing.T) {
	code := "plj_" + strings.Repeat("A", 43)
	j := Join{Server: "https://pitlane.ci.some-rather-long-domain.example.com:8443", Pin: "sha256//" + strings.Repeat("b", 43) + "=",
		Code: code, Name: "pitlane-3fa9c2-bake-abc123", CPUs: 2, Mem: 4 * gib, Labels: []string{"cloud", "ubicloud-de", "x86"}}
	s := WarmScript(j, false)
	if len(s) > 2000 {
		t.Fatalf("script of %d bytes is past Ubicloud's 2000:\n%s", len(s), s)
	}
	for _, want := range []string{
		"PITLANE_JOIN_CODE=" + api.ShellQuote(code) + " /usr/local/bin/pitlane machine join --no-service --server",
		"--name pitlane-3fa9c2-bake-abc123", "--label cloud --label ubicloud-de",
		"\n/usr/local/bin/pitlane agent --once\n",
		"rm -rf /var/log/journal/* /root/.config/pitlane ", "/root/.pitlane/agent/jobs",
		"docker ps -aq | xargs -r docker rm -fv", "docker volume ls -qf label=dev.pitlane.job | xargs -r docker volume rm",
		"journalctl --rotate --vacuum-time=1s", "/var/log/pitlane*", "/var/lib/cloud/instance*",
		"cloud-init clean --logs --machine-id", ": >/etc/machine-id",
		"docker volume ls -qf label=dev.pitlane.mirror | xargs -r docker volume rm",
		"exec >/dev/null 2>&1\nsync\nfstrim / || {",
		"echo " + BakeFailed, "printf '\\n%s\\n' " + BakeDone + " | con\npoweroff\n",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("warm script lacks %q:\n%s", want, s)
		}
	}
	// Images and the kept volumes stay: nothing prunes them.
	for _, never := range []string{"image prune", "image rm", "rmi", "volume prune", "system prune"} {
		if strings.Contains(s, never) {
			t.Fatalf("warm script has %q:\n%s", never, s)
		}
	}
	// The code appears once, before tracing starts, and only the trap prints to the console.
	join := strings.Index(s, "PITLANE_JOIN_CODE=")
	if strings.Count(s, code) != 1 || strings.Index(s, "set -x") < join || strings.Contains(s[:join], "set -x") || strings.Contains(s, "-eux") {
		t.Fatalf("the join code may be traced:\n%s", s)
	}
	if strings.Index(s, "pitlane agent --once") > strings.Index(s, "/root/.config/pitlane") {
		t.Fatal("cleanup before the job")
	}
	// The scan, then the trim, are the last steps: after all cleanup, right before BakeDone.
	if scan := warmScan("", warmDropped(false)); !strings.HasSuffix(s, scan+warmTrim+bakeEnd) {
		t.Fatalf("the scan and the trim are not the last steps before BakeDone:\n%s", s)
	}
	// A failure after the cleanup removed the log still prints BakeFailed, so the build ends then.
	trap := s[strings.Index(s, "trap '{"):]
	trap = trap[:strings.Index(trap, "\n")]
	out, _ := exec.Command("sh", "-c", "set -eu\ncon() { cat; }\n"+strings.ReplaceAll(trap, bootLog, filepath.Join(t.TempDir(), "gone"))+"\nexit 1\n").CombinedOutput()
	if !strings.HasSuffix(string(out), BakeFailed+"\n") {
		t.Fatalf("the trap without its log printed %q", out)
	}
	// keep_mirror keeps the mirror: neither removed nor scanned for.
	if k := WarmScript(j, true); strings.Contains(k, api.LabelMirror) || len(k) > 2000 {
		t.Fatalf("warm script with keep_mirror (%d bytes):\n%s", len(k), k)
	}
}

// warmScan fails the build, printing paths and names only, when anything that must not be
// captured is left, and when Docker cannot be asked.
func TestWarmScan(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	bin := t.TempDir()
	// A docker that lists $CTRS for ps, $JOBVOLS and $MIRRORS by label, and fails with $FAIL.
	stub := `#!/bin/sh
[ -z "$FAIL" ] || exit 1
case "$*" in
"ps -aq") echo $CTRS ;;
*label=dev.pitlane.job) echo $JOBVOLS ;;
*label=dev.pitlane.mirror) echo $MIRRORS ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	const secret = "plm_must-never-print"
	// run plants files ("@" at the end: a dangling link) under a new root, runs the scan, and
	// returns its output with the root cut out; "clean" says it passed.
	run := func(t *testing.T, keepMirror bool, plant string, env ...string) string {
		root := t.TempDir()
		if plant != "" {
			f := filepath.Join(root, strings.TrimSuffix(plant, "@"))
			err := os.MkdirAll(filepath.Dir(f), 0o755)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(plant, "@") {
				err = os.Symlink(filepath.Join(root, "nowhere"), f)
			} else {
				err = os.WriteFile(f, []byte("token: "+secret+"\n"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("sh", "-c", "set -eu\ncon() { cat; }\n"+warmScan(root, warmDropped(keepMirror))+"echo clean\n")
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, env...)
		out, _ := cmd.CombinedOutput()
		if strings.Contains(string(out), secret) {
			t.Fatalf("the scan printed what a file holds: %s", out)
		}
		return strings.ReplaceAll(string(out), root, "")
	}
	const left = "pitlane: left on disk: "
	for _, c := range []struct {
		keep       bool
		plant, env string
		want       string
	}{
		{want: "clean\n"},
		{plant: "/root/.config/pitlane/agent.yaml", want: left + "/root/.config/pitlane\n"},
		{plant: "/root/.pitlane/agent/jobs/j1/env", want: left + "/root/.pitlane/agent/jobs\n"},
		{plant: "/root/.pitlane/agent/probe/x", want: left + "/root/.pitlane/agent/probe\n"},
		{plant: "/root/.pitlane/agent/image-web.tar", want: left + "/root/.pitlane/agent/image-web.tar\n"},
		{plant: "/var/log/pitlane-boot.log", want: left + "/var/log/pitlane-boot.log\n"},
		{plant: "/var/lib/cloud/instance@", want: left + "/var/lib/cloud/instance\n"},
		{plant: "/var/lib/cloud/instances/i-1/user-data.txt", want: left + "/var/lib/cloud/instances\n"},
		{plant: "/var/log/cloud-init-output.log", want: left + "/var/log/cloud-init-output.log\n"},
		{plant: "/var/lib/cloud/seed/nocloud/user-data", want: left + "/var/lib/cloud/seed/nocloud/user-data\n"},
		{plant: "/root/.docker/config.json", want: left + "/root/.docker/config.json\n"},
		{env: "CTRS=c0ffee", want: left + "c0ffee\n"},
		{env: "JOBVOLS=pitlane-ws-j1", want: left + "pitlane-ws-j1\n"},
		{env: "MIRRORS=pitlane-git-o-p", want: left + "pitlane-git-o-p\n"},
		{keep: true, env: "MIRRORS=pitlane-git-o-p", want: "clean\n"},
		{keep: true, env: "FAIL=1", want: left + "(docker failed)\n"},
	} {
		var env []string
		if c.env != "" {
			env = []string{c.env}
		}
		if out := run(t, c.keep, c.plant, env...); out != c.want {
			t.Errorf("keep %v, %s%s: %q, want %q", c.keep, c.plant, c.env, out, c.want)
		}
	}
}

// Demand is the overflow jobs a provider could run, their class not paused; nothing else.
func TestDemand(t *testing.T) {
	in := input(job("a", 1, 1), Need{ID: "own", CPUs: 1, Mem: gib}, job("big", 64, 1), Need{ID: "c", CPUs: 1, Mem: gib, Overflow: true, Class: "e2e"})
	in.Limits = map[string]int{"e2e": 0}
	if d := Demand(in); len(d) != 1 || d[0].ID != "a" {
		t.Fatalf("demand: %+v", d)
	}
	in.Providers = nil
	if d := Demand(in); len(d) != 0 {
		t.Fatalf("demand without providers: %+v", d)
	}
}
