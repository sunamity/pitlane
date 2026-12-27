package cloud

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// Defaults of api.CloudConfig and api.CloudProvider.
const (
	DefaultMaxWorkers = 2
	DefaultCooldown   = 3 * time.Minute
	// A worker bills by the minute and a baked one boots in under a minute: one is not kept
	// waiting for work that may not come. Removal waits for the loop's next pass after this.
	DefaultMinLifetime = 0
	DefaultIdleTimeout = time.Minute
	DefaultBootTimeout = 10 * time.Minute
)

// Policy is an org's config with defaults applied and durations parsed (Policy of CloudConfig).
type Policy struct {
	MaxWorkers  int
	WaitExceeds time.Duration // scale_up_when_wait_exceeds
	Cooldown    time.Duration
	MinLifetime time.Duration
}

// ProviderPolicy is a provider's generic settings, parsed.
type ProviderPolicy struct {
	Name        string
	Priority    int
	MaxWorkers  int
	MaxCPUs     float64 // 0: no cap
	IdleTimeout time.Duration
	BootTimeout time.Duration
	Labels      []string // all of its workers' labels: "cloud", its name and its own
	Sizes       []Size   // smallest first
}

// LabelCloud is a label every cloud worker has.
const LabelCloud = "cloud"

func dur(s string, def time.Duration, what string) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := api.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s %q: want a duration like 5m or 1d", what, s)
	}
	return d, nil
}

// ParsePolicy applies the defaults to c.
func ParsePolicy(c api.CloudConfig) (Policy, error) {
	p := Policy{MaxWorkers: cmp.Or(c.MaxWorkers, DefaultMaxWorkers)}
	var err error
	if p.WaitExceeds, err = c.WaitExceeds(); err != nil {
		return p, err
	}
	if p.Cooldown, err = dur(c.Cooldown, DefaultCooldown, "cooldown"); err != nil {
		return p, err
	}
	if p.MinLifetime, err = dur(c.MinLifetime, DefaultMinLifetime, "min_lifetime"); err != nil {
		return p, err
	}
	if c.MaxWorkers < 0 {
		return p, fmt.Errorf("max_workers must not be negative")
	}
	return p, nil
}

// ParseProvider applies the defaults to p, with offered the sizes its kind offers.
func ParseProvider(p api.CloudProvider, offered []Size, maxWorkers int) (ProviderPolicy, error) {
	pp := ProviderPolicy{Name: p.Name, Priority: p.Priority, MaxWorkers: cmp.Or(p.MaxWorkers, maxWorkers), MaxCPUs: float64(p.MaxCPUs)}
	if p.MaxCPUs < 0 {
		return pp, fmt.Errorf("max_cpus must not be negative")
	}
	var err error
	if pp.IdleTimeout, err = dur(p.IdleTimeout, DefaultIdleTimeout, "idle_timeout"); err != nil {
		return pp, err
	}
	if pp.BootTimeout, err = dur(p.BootTimeout, DefaultBootTimeout, "boot_timeout"); err != nil {
		return pp, err
	}
	if pp.Sizes, err = SelectSizes(offered, p.Sizes); err != nil {
		return pp, err
	}
	if len(pp.Sizes) == 0 {
		return pp, fmt.Errorf("no sizes")
	}
	pp.Labels = slices.Compact(slices.Sorted(slices.Values(append([]string{LabelCloud, p.Name}, p.Labels...))))
	return pp, nil
}

// Need is a queued job as the planner sees it.
type Need struct {
	ID       string
	Project  string // a new worker boots from the prepared disk of most of its jobs' project
	CPUs     float64
	Mem      int64
	Requires []string
	Class    string // its cost class: at most its limit of it run on one worker (see bin.takes)
	// Overflow: no machine of the org's own is predicted to start it before it has waited
	// scale_up_when_wait_exceeds (api.Job.Overflow). OwnWait is how long it would wait for
	// them in all, the time waited so far included; 0 when none of them can run it.
	Overflow bool
	OwnWait  time.Duration
	// Exclude is the machines it no longer goes to (they failed it with an infrastructure error,
	// or handed it back for want of a builder): a worker among them has no room for it.
	Exclude []string
}

// LiveWorker is a worker of the org that is not gone, as the planner sees it.
type LiveWorker struct {
	Name     string
	Provider string
	State    string // api.Worker*
	CPUs     float64
	Mem      int64
	Labels   []string
	Created  time.Time
	// Jobs and Free are its machine's running jobs and free budget once joined.
	Jobs    int
	Free    Res
	Classes map[string]int // its running jobs per class
	// Limits are its own class limits (its size's, with any set on its machine over them),
	// under Input.Limits as sched.MergeLimits puts them.
	Limits    map[string]int
	IdleSince time.Time // zero while it runs a job, or has not joined
	Ending    bool      // its provider reclaims it soon
	// Bake is an image bake's VM: it holds its place in the caps, and nothing else (no room,
	// never drained or deleted by the plan; the server removes it when its bake ends).
	Bake bool
	// Offline is how long its joined machine has not called in (0: it calls in). An offline
	// worker is no room for demand; after OfflineRetire it is drained, and deleted once the
	// server has requeued its jobs.
	Offline time.Duration
}

// OfflineRetire is how long a joined worker's agent may stay silent before the worker is retired.
const OfflineRetire = 5 * time.Minute

// Res is CPU and memory.
type Res struct {
	CPUs float64
	Mem  int64
}

func (r Res) fits(n Need) bool { return n.CPUs <= r.CPUs+1e-9 && n.Mem <= r.Mem }

// Input is a snapshot to plan from.
type Input struct {
	Now       time.Time
	Policy    Policy
	Providers []ProviderPolicy // usable ones: a credential, not backing off
	Queue     []Need
	Workers   []LiveWorker
	LastScale time.Time      // the last scale-up
	Limits    map[string]int // class -> the most of it running on one machine (settings limits; a worker's own stand in)
}

// Start is a worker to start.
type Start struct {
	Provider string
	Size     Size
	Jobs     []string // the jobs it is sized for
}

// Remove is a worker to drain (Drain) or delete.
type Remove struct {
	Name   string
	Reason string
}

// Plan is what to do now.
type Plan struct {
	Start  []Start
	Drain  []Remove // stop taking jobs: idle long enough, or ending
	Delete []Remove // drained and empty: delete now
	Why    string   // the decision in words
}

// Demand is what waits for a cloud worker now: the queued overflow jobs that some provider of in
// could run, their class not paused (Decide scales up for these). A bake starts while overflow is
// on only when there are none.
func Demand(in Input) []Need {
	return overflowing(candidates(in))
}

// candidates are the queued jobs some provider of in could run, their class not paused.
func candidates(in Input) []Need {
	var cands []Need
	for _, n := range in.Queue {
		if limit, ok := in.Limits[n.Class]; n.Class != "" && ok && limit <= 0 {
			continue // its class is paused: no machine runs it, a new worker would not either
		}
		if slices.ContainsFunc(in.Providers, func(p ProviderPolicy) bool { return canRun(p, n) }) {
			cands = append(cands, n)
		}
	}
	return cands
}

// overflowing are the overflow jobs among ns.
func overflowing(ns []Need) []Need {
	var out []Need
	for _, n := range ns {
		if n.Overflow {
			out = append(out, n)
		}
	}
	return out
}

// Decide plans from in. It reads no clock and keeps no state.
//
// Scale up: a queued job counts as demand when it is an overflow job (no machine of the org's own
// is predicted to start it before it has waited scale_up_when_wait_exceeds) and some provider could run it
// (its requires among the provider's labels, its cost within a size). Demand first fills the
// room of workers that are starting or have room; the rest is packed onto new workers, each the
// smallest size that holds its jobs. No scale-up within cooldown of the last, nor past any cap.
//
// Scale down: a worker with no job for its provider's idle_timeout, older than min_lifetime, is
// drained, unless demand waits that it could take; a drained worker with no job is deleted. A
// worker its provider reclaims soon is drained at once.
func Decide(in Input) Plan {
	var plan Plan
	prov := map[string]ProviderPolicy{}
	for _, p := range in.Providers {
		prov[p.Name] = p
	}

	cands := candidates(in)
	demand := overflowing(cands)

	// Room of the workers there are: starting ones in full, joined ones what they have free.
	slices.SortStableFunc(demand, func(a, b Need) int { return cmp.Or(cmp.Compare(b.Mem, a.Mem), cmp.Compare(b.CPUs, a.CPUs)) })
	var room []*bin
	live := map[string]int{}
	cpus := map[string]float64{} // per provider, its live workers' vCPUs
	for _, w := range in.Workers {
		live[w.Provider]++
		cpus[w.Provider] += w.CPUs
		if w.Bake {
			continue
		}
		switch w.State {
		case api.WorkerCreating, api.WorkerStarting:
			room = append(room, &bin{name: w.Name, labels: w.Labels, free: Res{w.CPUs, w.Mem}, limits: w.Limits})
		case api.WorkerJoined:
			if !w.Ending && w.Offline == 0 {
				room = append(room, &bin{name: w.Name, labels: w.Labels, free: w.Free, classes: maps.Clone(w.Classes), limits: w.Limits})
			}
		}
	}
	var unmet []Need
	for _, n := range demand {
		placed := false
		for _, b := range room {
			if hasAll(b.labels, n.Requires) && !slices.Contains(n.Exclude, b.name) && b.takes(n, in.Limits) {
				b.add(n)
				placed = true
				break
			}
		}
		if !placed {
			unmet = append(unmet, n)
		}
	}

	// Scale down: decided before scale-up, from demand the workers there are could take.
	for _, w := range in.Workers {
		if w.Bake {
			continue
		}
		p, ok := prov[w.Provider]
		idle := p.IdleTimeout
		if !ok {
			idle = DefaultIdleTimeout
		}
		switch {
		case w.State == api.WorkerDraining:
			if w.Jobs == 0 {
				plan.Delete = append(plan.Delete, Remove{w.Name, "drained"})
			}
		case w.State == api.WorkerJoined && w.Ending:
			plan.Drain = append(plan.Drain, Remove{w.Name, "the provider reclaims it"})
		case w.State == api.WorkerJoined && w.Offline >= OfflineRetire:
			plan.Drain = append(plan.Drain, Remove{w.Name, fmt.Sprintf("its agent has not called in for %s", w.Offline.Round(time.Second))})
		case w.State == api.WorkerJoined && w.Jobs == 0 && !w.IdleSince.IsZero() &&
			in.Now.Sub(w.IdleSince) >= idle && in.Now.Sub(w.Created) >= in.Policy.MinLifetime:
			wanted := false
			for _, n := range demand {
				// A paused one has no room; nor has one the job excludes.
				free := bin{free: w.Free, classes: w.Classes, limits: w.Limits}
				if w.Offline == 0 && hasAll(w.Labels, n.Requires) && !slices.Contains(n.Exclude, w.Name) && free.takes(n, in.Limits) {
					wanted = true
				}
			}
			if !wanted {
				plan.Drain = append(plan.Drain, Remove{w.Name, fmt.Sprintf("idle for %s", in.Now.Sub(w.IdleSince).Round(time.Second))})
			}
		}
	}

	// Scale up.
	total := len(in.Workers)
	switch {
	case len(unmet) == 0:
		plan.Why = whyNoDemand(len(in.Queue), len(cands), len(demand), in)
		return plan
	case !in.LastScale.IsZero() && in.Now.Sub(in.LastScale) < in.Policy.Cooldown:
		plan.Why = fmt.Sprintf("%s wait for a worker; cooldown until %s", jobs(len(unmet)), in.LastScale.Add(in.Policy.Cooldown).UTC().Format(time.TimeOnly))
		return plan
	case total >= in.Policy.MaxWorkers:
		plan.Why = fmt.Sprintf("%s wait for a worker; at max_workers (%d)", jobs(len(unmet)), in.Policy.MaxWorkers)
		return plan
	}
	order := slices.Clone(in.Providers)
	slices.SortStableFunc(order, func(a, b ProviderPolicy) int { return cmp.Compare(a.Priority, b.Priority) })
	rest := unmet
	var notes []string
	for len(rest) > 0 && total < in.Policy.MaxWorkers {
		// The best provider for the first (largest) job left: by priority, then by the cost of
		// the size that holds it.
		var best *ProviderPolicy
		var bestSize Size
		var bestSizes []Size
		atCPUs := ""
		for i := range order {
			p := &order[i]
			if live[p.Name] >= p.MaxWorkers || !canRun(*p, rest[0]) {
				continue
			}
			// The sizes that keep it within max_cpus; one of them must hold the job.
			sizes := p.Sizes
			if p.MaxCPUs > 0 {
				sizes = slices.DeleteFunc(slices.Clone(p.Sizes), func(s Size) bool { return cpus[p.Name]+s.CPUs > p.MaxCPUs+1e-9 })
				if len(sizes) == 0 || !(Res{sizes[len(sizes)-1].CPUs, sizes[len(sizes)-1].Mem}).fits(rest[0]) {
					atCPUs = fmt.Sprintf("%s at its max_cpus (%d of %d vCPUs)", p.Name, int(cpus[p.Name]), int(p.MaxCPUs))
					continue
				}
			}
			s := smallest(sizes, []Need{rest[0]}, in.Limits)
			if best == nil || p.Priority < best.Priority || p.Priority == best.Priority && cheaper(s, bestSize) {
				best, bestSize, bestSizes = p, s, sizes
			}
		}
		if best == nil {
			why := "at its max_workers"
			if atCPUs != "" {
				why = "at its max_workers or max_cpus: " + atCPUs
			}
			notes = append(notes, fmt.Sprintf("%s: every provider that could run it is %s", rest[0].ID, why))
			rest = rest[1:]
			continue
		}
		// Pack onto the largest size, then shrink to the smallest that holds what was packed.
		// A class limit holds on a worker as on any machine: no more of a class than it allows
		// (its size's own limits stand in for the settings').
		// The largest size that may take the first job: a larger one may forbid its class.
		big := bestSizes[len(bestSizes)-1]
		first := map[string]int{}
		if rest[0].Class != "" {
			first[rest[0].Class] = 1
		}
		for i := len(bestSizes) - 1; i >= 0; i-- {
			if z := bestSizes[i]; (Res{z.CPUs, z.Mem}).fits(rest[0]) && allows(z, first, in.Limits) {
				big = z
				break
			}
		}
		b := &bin{free: Res{big.CPUs, big.Mem}, limits: big.Limits}
		var packed, left []Need
		for _, n := range rest {
			if canRun(*best, n) && b.takes(n, in.Limits) {
				b.add(n)
				packed = append(packed, n)
			} else {
				left = append(left, n)
			}
		}
		if len(packed) == 0 { // nothing fits a new worker after all: never start one empty
			notes = append(notes, fmt.Sprintf("%s: no new worker could take it", rest[0].ID))
			rest = rest[1:]
			continue
		}
		st := Start{Provider: best.Name, Size: smallest(bestSizes, packed, in.Limits)}
		cpus[best.Name] += st.Size.CPUs
		for _, n := range packed {
			st.Jobs = append(st.Jobs, n.ID)
		}
		plan.Start = append(plan.Start, st)
		live[best.Name]++
		total++
		rest = left
	}
	var parts []string
	for _, s := range plan.Start {
		parts = append(parts, fmt.Sprintf("%s on %s for %s", s.Size.Name, s.Provider, jobs(len(s.Jobs))))
	}
	plan.Why = fmt.Sprintf("%s wait for a worker: starting %s", jobs(len(unmet)), strings.Join(parts, ", "))
	if len(plan.Start) == 0 {
		plan.Why = fmt.Sprintf("%s wait for a worker; no provider has room", jobs(len(unmet)))
	}
	if len(rest) > 0 && len(plan.Start) > 0 {
		plan.Why += fmt.Sprintf("; %s left for later (max_workers %d)", jobs(len(rest)), in.Policy.MaxWorkers)
	}
	if len(notes) > 0 {
		plan.Why += "; " + strings.Join(notes, "; ")
	}
	return plan
}

// bin is a worker's room as demand is placed: what it has free, its jobs per class and its own
// class limits.
type bin struct {
	name    string // the worker's (its machine's) name; "" for a new one
	labels  []string
	free    Res
	classes map[string]int
	limits  map[string]int
}

// takes is whether n fits b now: its room, and its class below the limit in force on b, b's own
// over the org's (limits).
func (b *bin) takes(n Need, limits map[string]int) bool {
	return b.free.fits(n) && sched.ClassOpen(n.Class, b.classes[n.Class], sched.MergeLimits(limits, b.limits))
}

func (b *bin) add(n Need) {
	b.free.CPUs -= n.CPUs
	b.free.Mem -= n.Mem
	if n.Class != "" {
		if b.classes == nil {
			b.classes = map[string]int{}
		}
		b.classes[n.Class]++
	}
}

func whyNoDemand(queued, cands, demand int, in Input) string {
	switch {
	case queued == 0:
		return "no jobs wait"
	case cands == 0:
		return fmt.Sprintf("%s wait, none a cloud worker could run (labels or size)", jobs(queued))
	case demand == 0:
		return fmt.Sprintf("%s wait; the org's machines start them before they have waited scale_up_when_wait_exceeds (%s)", jobs(cands), in.Policy.WaitExceeds)
	}
	return fmt.Sprintf("%s wait; the workers there are have room", jobs(demand))
}

func jobs(n int) string {
	if n == 1 {
		return "1 job"
	}
	return fmt.Sprintf("%d jobs", n)
}

func canRun(p ProviderPolicy, n Need) bool {
	return Fits(p.Sizes[len(p.Sizes)-1], p.Labels, n)
}

// Fits is whether a VM of size with labels can run n: its labels hold n's requires, and its
// CPUs and memory n's cost.
func Fits(size Size, labels []string, n Need) bool {
	return hasAll(labels, n.Requires) && Res{size.CPUs, size.Mem}.fits(n)
}

// smallest is the cheapest size (else the smallest) whose room holds all of ns; the largest if
// none does. sizes are smallest first.
func smallest(sizes []Size, ns []Need, limits map[string]int) Size {
	var need Res
	classes := map[string]int{}
	for _, n := range ns {
		need.CPUs += n.CPUs
		need.Mem += n.Mem
		if n.Class != "" {
			classes[n.Class]++
		}
	}
	var best *Size
	for i, s := range sizes {
		if need.CPUs <= s.CPUs+1e-9 && need.Mem <= s.Mem && allows(s, classes, limits) && (best == nil || cheaper(s, *best)) {
			best = &sizes[i]
		}
	}
	if best == nil {
		return sizes[len(sizes)-1]
	}
	return *best
}

// allows is whether a worker of size s may run classes (class -> jobs) at once by the limits in
// force on it: its own over the org's (limits).
func allows(s Size, classes, limits map[string]int) bool {
	in := sched.MergeLimits(limits, s.Limits)
	for class, n := range classes {
		if !sched.ClassOpen(class, n-1, in) {
			return false
		}
	}
	return true
}

func cheaper(a, b Size) bool {
	if a.CostPerHour > 0 && b.CostPerHour > 0 && a.CostPerHour != b.CostPerHour {
		return a.CostPerHour < b.CostPerHour
	}
	return a.CPUs < b.CPUs || a.CPUs == b.CPUs && a.Mem < b.Mem
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}
