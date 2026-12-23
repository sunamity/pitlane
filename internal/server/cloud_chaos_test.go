package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/cloudtest"
	"github.com/sunamity/pitlane/internal/store"
)

// chaosStore lets the test act just before and just after each read and write the server makes
// about cloud workers and machines: whatever the loop read may be old by its next write.
type chaosStore struct {
	store.Store
	hook func(op string)
	down *atomic.Bool // the server died: none of its calls goes through
}

var errDown = errors.New("the server is down")

func (c *chaosStore) Machines(ctx context.Context, org string) ([]api.Machine, error) {
	if c.down.Load() {
		return nil, errDown
	}
	c.hook("machines")
	defer c.hook("machines read")
	return c.Store.Machines(ctx, org)
}

func (c *chaosStore) CloudWorkers(ctx context.Context, org string) ([]api.CloudWorker, error) {
	if c.down.Load() {
		return nil, errDown
	}
	c.hook("workers")
	defer c.hook("workers read")
	return c.Store.CloudWorkers(ctx, org)
}

func (c *chaosStore) CloudConfig(ctx context.Context, org string) (api.CloudConfig, error) {
	if c.down.Load() {
		return api.CloudConfig{}, errDown
	}
	c.hook("config")
	defer c.hook("config read")
	return c.Store.CloudConfig(ctx, org)
}

func (c *chaosStore) CloudWorkerStep(ctx context.Context, org, name string, st store.WorkerStep) (api.CloudWorker, error) {
	if c.down.Load() {
		return api.CloudWorker{}, errDown
	}
	c.hook("step " + strconv.Itoa(int(st.Kind)))
	defer c.hook("stepped")
	return c.Store.CloudWorkerStep(ctx, org, name, st)
}

func (c *chaosStore) CreateCloudWorker(ctx context.Context, org string, w api.CloudWorker, admit func(api.CloudConfig, []api.CloudWorker) error) error {
	if c.down.Load() {
		return errDown
	}
	c.hook("create")
	defer c.hook("created")
	return c.Store.CreateCloudWorker(ctx, org, w, admit)
}

func (c *chaosStore) Jobs(ctx context.Context, org string, f api.JobFilter) ([]api.Job, error) {
	if c.down.Load() {
		return nil, errDown
	}
	c.hook("jobs")
	return c.Store.Jobs(ctx, org, f)
}

// chaos acts at random at the hook points, through the API as an operator, a worker's agent
// and the provider would, and checks the rules as it goes.
type chaos struct {
	h       *cloudHarness
	base    store.Store
	fake    *cloudtest.Fake
	max     int
	mu      sync.Mutex // one action at a time; the actions' own store calls do not act
	on      atomic.Bool
	rng     *rand.Rand
	tokens  map[string]string // machine -> token
	tried   map[string]bool   // VM names a join was tried with
	leases  []api.Lease
	tokOf   map[string]string // job -> machine token
	onM     map[string]string // job -> machine it was leased on
	down    atomic.Bool       // the server died mid-pass (restart)
	restart bool              // it restarts after this pass
	writers sync.WaitGroup    // config writes running beside the loop

	lmu     sync.Mutex // the fields below, also written by the config writers
	trace   []string
	broken  []string
	cur     api.CloudConfig   // the config last written
	writing []api.CloudConfig // configs being written now
}

func (c *chaos) log(format string, args ...any) {
	c.lmu.Lock()
	defer c.lmu.Unlock()
	c.trace = append(c.trace, fmt.Sprintf(format, args...))
}

func (c *chaos) fail(format string, args ...any) {
	c.lmu.Lock()
	defer c.lmu.Unlock()
	c.broken = append(c.broken, fmt.Sprintf(format, args...))
}

func (c *chaos) failures() []string {
	c.lmu.Lock()
	defer c.lmu.Unlock()
	return slices.Clone(c.broken)
}

// limit is the most workers a config written or being written allows (0 while all are off).
func (c *chaos) limit() int {
	c.lmu.Lock()
	defer c.lmu.Unlock()
	n := 0
	for _, cfg := range append([]api.CloudConfig{c.cur}, c.writing...) {
		if cfg.Enabled && len(cfg.Providers) > 0 {
			n = max(n, cfg.MaxWorkers)
		}
	}
	return n
}

// write puts cfg beside the loop, as another operator would: the loop may hold the lock config
// changes wait for. Turning overflow off always works: it is the emergency stop.
func (c *chaos) write(at string, cfg api.CloudConfig) {
	c.lmu.Lock()
	c.writing = append(c.writing, cfg)
	c.lmu.Unlock()
	c.writers.Add(1)
	go func() {
		defer c.writers.Done()
		code, b := c.do("PUT", "/v1/cloud/config", c.h.admin, cfg)
		c.log("%s: config enabled=%v max=%d sizes=%v providers=%d -> %d %s", at, cfg.Enabled, cfg.MaxWorkers, sizeNames(cfg), len(cfg.Providers), code, bytes.TrimSpace(b))
		c.lmu.Lock()
		if i := slices.IndexFunc(c.writing, func(w api.CloudConfig) bool { return reflect.DeepEqual(w, cfg) }); i >= 0 {
			c.writing = slices.Delete(c.writing, i, i+1)
		}
		if code == http.StatusOK {
			c.cur = cfg
		}
		c.lmu.Unlock()
		// Off with its providers kept is the emergency stop; removing a provider waits for its VMs.
		if !cfg.Enabled && len(cfg.Providers) > 0 && code != http.StatusOK && !c.down.Load() {
			c.fail("turning overflow off was refused: %d %s", code, bytes.TrimSpace(b))
		}
	}()
}

func sizeNames(cfg api.CloudConfig) []string {
	var out []string
	for _, p := range cfg.Providers {
		for _, z := range p.Sizes {
			out = append(out, z.Name)
		}
	}
	return out
}

// hook acts with some chance, unless an action runs already.
func (c *chaos) hook(op string) {
	if !c.on.Load() || !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	if c.rng.Intn(3) == 0 {
		c.act(op)
	}
}

// providerHook acts like hook, and checks at each delete that nothing runs or leases there.
func (c *chaos) providerHook(op, arg string) {
	if op == "destroy" {
		c.checkDestroy(arg)
	}
	if op == "provisioned" {
		c.checkMax("a VM was just made")
	}
	if (op == "provision" || op == "provisioned") && c.lag(op, arg) {
		return
	}
	if op == "provision" && c.die(arg) {
		return
	}
	c.hook("provider " + op)
}

// lag plays a slow create: while the provider makes VM name, the operator removes its worker,
// sometimes long enough after that its record is gone before the provider answers. The late
// answer must not bring the record back; its VM is counted and deleted.
func (c *chaos) lag(op, name string) bool {
	if !c.on.Load() || !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	if c.rng.Intn(4) != 0 { // the random source only under mu: config writers act beside the loop
		return false
	}
	force := c.rng.Intn(2) == 0
	code, b := c.do("POST", "/v1/cloud/workers/remove", c.h.admin, api.CloudRemoveRequest{Name: name, Force: force})
	c.log("provider %s (slow): remove %s force=%v -> %d %s", op, name, force, code, bytes.TrimSpace(b))
	if c.rng.Intn(2) == 0 {
		c.h.clk.Add(creatingGrace + time.Second)
		code, b = c.do("POST", "/v1/cloud/workers/remove", c.h.admin, api.CloudRemoveRequest{Name: name, Force: force})
		c.log("provider %s (slow): +%s, remove %s -> %d %s", op, creatingGrace+time.Second, name, code, bytes.TrimSpace(b))
	}
	return true
}

// die plays a server that dies while the provider makes VM name: the create's answer is lost
// (the VM appears a few lists later), nothing more of the pass reaches the store, and the
// server restarts after it, its creates in flight forgotten.
func (c *chaos) die(name string) bool {
	if !c.on.Load() || !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	if c.rng.Intn(6) != 0 {
		return false
	}
	c.fake.Late(1 + c.rng.Intn(3))
	c.down.Store(true)
	c.restart = true
	c.log("provider provision %s: the server dies mid-create", name)
	return true
}

func (c *chaos) do(method, path, token string, body any) (int, []byte) {
	resp, b := c.h.do(method, path, token, body)
	return resp.StatusCode, b
}

func (c *chaos) act(at string) {
	prefix := c.h.srv.cloud.prefix
	switch n := c.rng.Intn(19); n {
	case 0, 1: // a worker's agent joins with the code in its boot script
		for name := range c.fake.Live() {
			if !strings.HasPrefix(name, prefix) || c.tried[name] {
				continue
			}
			script, _ := c.fake.Script(name)
			m := codeRE.FindStringSubmatch(script)
			if m == nil {
				continue
			}
			c.tried[name] = true
			code, b := c.do("POST", "/v1/machines/join", "", api.JoinRequest{Code: m[1], Name: name, Budget: api.Budget{CPUs: 4, Memory: "12GiB"},
				Platform: "linux/amd64", Version: "test", Labels: []string{"cloud", "fake1"}})
			c.log("%s: join %s -> %d", at, name, code)
			if code != http.StatusOK {
				c.log("  %s", bytes.TrimSpace(b))
			}
			if code == http.StatusOK {
				var res api.JoinResult
				json.Unmarshal(b, &res)
				c.tokens[res.Machine.Name] = res.Token
			}
			return
		}
	case 2, 3: // a joined agent polls for a job
		for _, m := range slices.Sorted(maps.Keys(c.tokens)) {
			code, b := c.do("POST", "/v1/machine/lease", c.tokens[m], api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 1, Running: []string{}})
			c.log("%s: lease on %s -> %d", at, m, code)
			if code == http.StatusOK {
				var l api.Lease
				json.Unmarshal(b, &l)
				c.leases = append(c.leases, l)
				c.tokOf[l.JobID] = c.tokens[m]
				c.onM[l.JobID] = m
				if _, ok := c.fake.Live()[m]; !ok {
					c.fail("lease of %s on %s, whose VM is deleted", l.JobID, m)
				}
				if j, _ := c.base.Job(context.Background(), api.DefaultOrg, l.JobID); j.Pin != "" && j.Pin != m {
					c.fail("job %s, pinned to %s, leased on %s", l.JobID, j.Pin, m)
				}
			}
			return
		}
	case 4: // a job ends: passed, failed, back to the queue (yielded), or its agent is lost
		if len(c.leases) > 0 {
			i := c.rng.Intn(len(c.leases))
			l := c.leases[i]
			c.leases = slices.Delete(c.leases, i, i+1)
			j, _ := c.base.Job(context.Background(), api.DefaultOrg, l.JobID)
			rep := []api.Report{{State: api.StatePassed, ExitCode: new(int)}, {State: api.StateFailed, ExitCode: new(1)}, {State: api.StateYielded}, {}}[c.rng.Intn(4)]
			if rep.State == "" {
				if j.Pin != "" { // a build's agent: its build ends at its limit (no lease sweep runs here)
					c.log("%s: the agent running %s is lost", at, l.JobID)
					return
				}
				rep = api.Report{State: api.StatePassed, ExitCode: new(int)}
			}
			// A result counts only from the lease the job is on: one a forced remove ended is refused.
			current := j.State == api.StateRunning && j.Machine == c.onM[l.JobID]
			code, _ := c.do("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, c.tokOf[l.JobID], rep)
			c.log("%s: report %s %s -> %d", at, l.JobID, rep.State, code)
			if code < 300 && !current {
				c.fail("result of %s accepted from %s, a lease that ended (job %s on %q)", l.JobID, c.onM[l.JobID], j.State, j.Machine)
			}
		}
	case 14: // a prepared disk's VM powers off, its script ended: the server decides on its capture
		c.fake.FinishBake()
		c.log("%s: hanging builds end", at)
	case 5: // an operator resumes a machine
		if ms := slices.Sorted(maps.Keys(c.tokens)); len(ms) > 0 {
			m := ms[c.rng.Intn(len(ms))]
			code, _ := c.do("POST", "/v1/machines/"+m+"/resume", c.h.admin, nil)
			c.log("%s: resume %s -> %d", at, m, code)
		}
	case 6: // an operator removes a worker
		ws, _ := c.base.CloudWorkers(context.Background(), api.DefaultOrg)
		var names []string
		for _, w := range ws {
			if w.State != api.WorkerGone {
				names = append(names, w.Name)
			}
		}
		if len(names) > 0 {
			name, force := names[c.rng.Intn(len(names))], c.rng.Intn(2) == 0
			code, b := c.do("POST", "/v1/cloud/workers/remove", c.h.admin, api.CloudRemoveRequest{Name: name, Force: force})
			c.log("%s: remove %s force=%v -> %d %s", at, name, force, code, bytes.TrimSpace(b))
		}
	case 7: // an operator changes the config: on or off, its caps and sizes
		cfg := c.config(c.rng.Intn(3) != 0)
		cfg.MaxWorkers = 1 + c.rng.Intn(c.max)
		if c.rng.Intn(2) == 0 {
			all := cloudtest.Sizes()
			z := all[c.rng.Intn(len(all))]
			cfg.Providers[0].Sizes = []api.CloudSize{{Name: z.Name}}
		}
		if c.rng.Intn(3) == 0 {
			cfg.Providers = []api.CloudProvider{}
		}
		c.write(at, cfg)
	case 15: // the provider finishes deletes late, or a create after its answer
		if c.rng.Intn(2) == 0 {
			c.fake.SlowDelete(c.rng.Intn(4))
			c.log("%s: deletes slow", at)
		} else {
			c.fake.Late(1 + c.rng.Intn(3))
			c.log("%s: next create late", at)
		}
	case 16: // the server dies here (mid-create when at a create), and restarts after the pass
		if strings.HasPrefix(at, "provider provision") {
			c.fake.Late(1 + c.rng.Intn(3))
		}
		c.down.Store(true)
		c.restart = true
		c.log("%s: the server dies", at)
	case 8: // the provider fails to delete, or deletes again
		if c.rng.Intn(2) == 0 {
			c.fake.FailDestroy(errors.New("delete refused for now"))
		} else {
			c.fake.FailDestroy(nil)
		}
		c.log("%s: destroy faults toggled", at)
	case 9: // the provider fails to list, or lists again
		if c.rng.Intn(2) == 0 {
			c.fake.FailList(errors.New("list failed"))
		} else {
			c.fake.FailList(nil)
		}
		c.log("%s: list faults toggled", at)
	case 10: // the next create is unclear (made, but answered with a timeout)
		c.fake.Unclear()
		c.log("%s: next create unclear", at)
	case 11: // the next create is refused, or fails unclearly without a VM
		if c.rng.Intn(2) == 0 {
			c.fake.FailProvision(fmt.Errorf("%w: quota", cloud.ErrRefused))
		} else {
			c.fake.FailProvision(errors.New("connection reset"))
		}
		c.log("%s: next create fails", at)
	case 17: // an operator builds the release image or web's prepared disk: refused while a job waits
		// for a cloud worker or the caps are full, and while another build runs. Some builds take
		// long (until their limit, or the calm below); a prepared disk's VM joins (case 0, 1) and
		// takes its pinned job (case 2, 3) like a worker.
		path, req, what := "/v1/cloud/bake", any(api.CloudBakeRequest{Provider: "fake1"}), "the image"
		warm := c.rng.Intn(2) == 0
		if warm {
			path, req, what = "/v1/cloud/warm/build", api.CloudWarmRequest{Provider: "fake1", Project: "web"}, "web's prepared disk"
		}
		c.fake.SetBakeHang(c.rng.Intn(2) == 0 || warm) // a prepared disk's VM stays to join
		// Beside the loop, like a config write: the loop may hold the lock a bake's start waits for.
		c.writers.Add(1)
		go func() {
			defer c.writers.Done()
			code, b := c.do("POST", path, c.h.admin, req)
			c.log("%s: build %s -> %d %s", at, what, code, bytes.TrimSpace(b))
		}()
	case 12, 13: // more work
		c.h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
		c.log("%s: submit", at)
	default: // time passes
		d := time.Duration(c.rng.Intn(4)) * time.Minute
		c.h.clk.Add(d)
		c.log("%s: +%s", at, d)
	}
}

func (c *chaos) config(enabled bool) api.CloudConfig {
	return api.CloudConfig{Enabled: enabled, MaxWorkers: c.max,
		Providers: []api.CloudProvider{{Name: "fake1", Kind: cloudtest.Kind, Credential: c.h.cred, IdleTimeout: "2m"}}}
}

// checkDestroy: when a VM is deleted, no machine is left on it to lease or run a job. A prepared
// disk's build deletes its VM before the server removes its machine, which runs nothing but the
// job pinned to it; the build's end cancels that job.
func (c *chaos) checkDestroy(id string) {
	name := ""
	for n, w := range c.fake.Live() {
		if w.ID == id {
			name = n
		}
	}
	ctx := context.Background()
	ws, _ := c.base.CloudWorkers(ctx, api.DefaultOrg)
	warm := slices.ContainsFunc(ws, func(w api.CloudWorker) bool { return w.Name == name && w.Bake && w.Warm != "" })
	ms, _ := c.base.Machines(ctx, api.DefaultOrg)
	for _, m := range ms {
		if m.CloudWorker == "" || m.CloudWorker != name {
			continue
		}
		if !warm {
			c.fail("VM %s (%s) is deleted while machine %s (%s, jobs %v) is on it", name, id, m.Name, m.State, m.Jobs)
		}
		for _, id := range m.Jobs {
			if j, err := c.base.Job(ctx, api.DefaultOrg, id); err == nil && j.Pin != m.Name {
				c.fail("job %s, not pinned to it, on machine %s of a prepared disk's build", id, m.Name)
			}
		}
	}
}

func (c *chaos) checkMax(when string) {
	n := 0
	for name := range c.fake.Live() {
		if strings.HasPrefix(name, c.h.srv.cloud.prefix) {
			n++
		}
	}
	// The caps of the config written (or being written): a lower one is refused while more
	// workers are there. Turned off, VMs only go.
	if lim := c.limit(); n > c.max || lim > 0 && n > lim && when == "a VM was just made" {
		c.fail("%d VMs, max_workers %d of %d (%s)", n, lim, c.max, when)
	}
}

// checkOwned: every VM of this server has a record that is not gone.
func (c *chaos) checkOwned() {
	ws, _ := c.base.CloudWorkers(context.Background(), api.DefaultOrg)
	for name, vm := range c.fake.Live() {
		if !strings.HasPrefix(name, c.h.srv.cloud.prefix) {
			continue
		}
		if !slices.ContainsFunc(ws, func(w api.CloudWorker) bool {
			return w.State != api.WorkerGone && (w.ID == vm.ID || w.ID == "" && w.Name == name)
		}) {
			c.fail("VM %s (%s) has no record", name, vm.ID)
		}
	}
}

// checkCaptured: every version of web's prepared disk was captured from a build whose pinned job
// passed, ran here, on that build's machine. A version whose build has not yet recorded its end
// is checked at a later call; at the end (all) none may be left unchecked.
func (c *chaos) checkCaptured(all bool) {
	ctx := context.Background()
	ws, _ := c.base.CloudWorkers(ctx, api.DefaultOrg)
	for _, v := range c.fake.WarmOf(cloud.WarmKey(api.DefaultOrg, "web")) {
		i := slices.IndexFunc(ws, func(w api.CloudWorker) bool {
			return w.Warm == "web" && w.Reason == "image build done: prepared disk "+v.Ref
		})
		if i < 0 {
			if all {
				c.fail("version %s of web's prepared disk has no build that made it", v.Version)
			}
			continue
		}
		w := ws[i]
		if len(w.Jobs) != 1 {
			c.fail("version %s captured from %s, which has jobs %v", v.Version, w.Name, w.Jobs)
			continue
		}
		if j, err := c.base.Job(ctx, api.DefaultOrg, w.Jobs[0]); err != nil || j.State != api.StatePassed || j.Machine != w.Name || j.Pin != w.Name || j.CachedFrom != "" {
			c.fail("version %s captured from %s, whose job %s is %s on %q (pin %q) %v", v.Version, w.Name, w.Jobs[0], j.State, j.Machine, j.Pin, err)
		}
	}
}

// state is the records, VMs and machines, for the trace.
func (c *chaos) state() string {
	var b strings.Builder
	ws, _ := c.base.CloudWorkers(context.Background(), api.DefaultOrg)
	for _, w := range ws {
		if w.State != api.WorkerGone {
			fmt.Fprintf(&b, "[%s %s %s] ", strings.TrimPrefix(w.Name, c.h.srv.cloud.prefix), w.State, w.ID)
		}
	}
	for name, vm := range c.fake.Live() {
		fmt.Fprintf(&b, "vm(%s %s %s) ", strings.TrimPrefix(name, c.h.srv.cloud.prefix), vm.ID, vm.State)
	}
	ms, _ := c.base.Machines(context.Background(), api.DefaultOrg)
	for _, m := range ms {
		fmt.Fprintf(&b, "m(%s %s %v) ", strings.TrimPrefix(m.Name, c.h.srv.cloud.prefix), m.State, m.Jobs)
	}
	c.h.srv.cloud.mu.Lock()
	fmt.Fprintf(&b, "| %s %v", c.h.srv.cloud.decision, c.h.srv.cloud.notes)
	c.h.srv.cloud.mu.Unlock()
	return b.String()
}

// The loop, operators, agents and the provider act in many orders: at random points between the
// loop's reads and writes, with failed, slow and unclear provider answers, and bakes beside
// them. Whatever the order: no
// VM is deleted while a machine is on it (so no lease outlives its VM), every VM has a record,
// there are never more VMs than max_workers, and once things calm down, overflow off removes
// everything. PITLANE_CHAOS_SEED replays one seed; PITLANE_CHAOS_RUNS sets how many.
func TestCloudInterleavings(t *testing.T) {
	runs := 40
	if v, err := strconv.Atoi(os.Getenv("PITLANE_CHAOS_RUNS")); err == nil {
		runs = v
	}
	seeds := make([]int64, runs)
	for i := range seeds {
		seeds[i] = int64(i + 1)
	}
	if v, err := strconv.ParseInt(os.Getenv("PITLANE_CHAOS_SEED"), 10, 64); err == nil {
		seeds = []int64{v}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { chaosRun(t, seed) })
	}
}

func chaosRun(t *testing.T, seed int64) {
	// It can bake the release image and build web's prepared disk; only cloud workers run jobs.
	h, _, _, _ := newWarmHarness(t)
	if resp, b := h.do("DELETE", "/v1/machines/own", h.admin, nil); resp.StatusCode >= 300 {
		t.Fatalf("removing own: %d %s", resp.StatusCode, b)
	}
	c := &chaos{h: h, base: h.srv.store, max: 3, rng: rand.New(rand.NewSource(seed)), tokens: map[string]string{},
		tried: map[string]bool{}, tokOf: map[string]string{}, onM: map[string]string{}}
	c.cur = c.config(true)
	h.call("PUT", "/v1/cloud/config", h.admin, c.cur, &api.CloudConfig{})
	h.submit(3, api.Cost{CPUs: 1, Memory: "1GiB"})
	h.tick()
	c.fake = cloudtest.Get(h.cred)
	h.stopLoops() // the store is swapped below; the test drives the loop itself
	// Stopping the loops stops the cloud's background work too: bakes start again from here.
	h.srv.cloud.mu.Lock()
	h.srv.cloud.stopping = false
	h.srv.cloud.life, h.srv.cloud.stop = context.WithCancel(context.Background())
	h.srv.cloud.mu.Unlock()
	defer h.srv.cloud.stop()
	h.srv.store = &chaosStore{Store: h.srv.store, hook: c.hook, down: &c.down}
	c.fake.SetHook(c.providerHook)
	defer func() {
		if t.Failed() || len(c.failures()) > 0 {
			t.Logf("seed %d (replay: PITLANE_CHAOS_SEED=%d go test -run 'TestCloudInterleavings' ./internal/server)\n%s",
				seed, seed, strings.Join(c.trace, "\n"))
		}
	}()
	for i := range 60 {
		c.on.Store(true)
		err := h.srv.cloudTick(context.Background(), api.DefaultOrg)
		c.on.Store(false)
		c.writers.Wait()
		if c.restart { // what it had in memory is lost; the records and VMs stay
			c.restart = false
			c.down.Store(false)
			h.restartCloud()
		}
		c.log("tick %d: %v; %s", i, err, c.state())
		c.checkOwned()
		c.checkMax("after a tick")
		c.checkCaptured(false)
		h.clk.Add(30 * time.Second)
		if b := c.failures(); len(b) > 0 {
			t.Fatalf("broken: %s", strings.Join(b, "; "))
		}
	}

	// Calm: no faults, every job ends, overflow off; the loop removes everything.
	c.fake.SetBakeHang(false)
	c.fake.ReleaseBake()
	h.srv.cloud.bg.Wait() // a bake ends: it uses the store swapped back below
	c.fake.SetHook(nil)
	c.fake.FailDestroy(nil)
	c.fake.FailList(nil)
	c.fake.SlowDelete(0)
	h.srv.store = c.base
	h.call("PUT", "/v1/cloud/config", h.admin, c.config(false), &api.CloudConfig{})
	for _, l := range c.leases {
		c.do("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, c.tokOf[l.JobID], api.Report{State: api.StatePassed, ExitCode: new(int)})
	}
	for range 20 { // past unclearHold: a worker the provider never confirmed is given up then
		if err := h.srv.cloudTick(context.Background(), api.DefaultOrg); err != nil {
			t.Fatal(err)
		}
		h.clk.Add(time.Minute)
	}
	if os.Getenv("PITLANE_CHAOS_TRACE") != "" {
		t.Logf("trace:\n%s", strings.Join(c.trace, "\n"))
	}
	ws, _ := c.base.CloudWorkers(context.Background(), api.DefaultOrg)
	for _, w := range ws {
		if w.State != api.WorkerGone {
			t.Errorf("after calm: worker %s is %s (%s)", w.Name, w.State, w.Reason)
		}
	}
	for name := range c.fake.Live() {
		if strings.HasPrefix(name, h.srv.cloud.prefix) {
			t.Errorf("after calm: VM %s is left", name)
		}
	}
	ms, _ := c.base.Machines(context.Background(), api.DefaultOrg)
	for _, m := range ms {
		if m.CloudWorker != "" {
			t.Errorf("after calm: machine %s of worker %s is left", m.Name, m.CloudWorker)
		}
	}
	// Every build ended with its job finished or cancelled, and only a passed one made a version.
	jobs, _ := c.base.Jobs(context.Background(), api.DefaultOrg, api.JobFilter{States: []string{api.StateQueued, api.StateRunning}, Limit: 1000})
	for _, j := range jobs {
		if j.Pin != "" {
			t.Errorf("after calm: job %s pinned to %s is %s", j.ID, j.Pin, j.State)
		}
	}
	c.checkCaptured(true)
	if b := c.failures(); len(b) > 0 {
		t.Errorf("broken: %s", strings.Join(b, "; "))
	}
}
