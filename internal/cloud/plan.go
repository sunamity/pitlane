package cloud

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Defaults of api.CloudConfig and api.CloudProvider.
const (
	DefaultMaxWorkers   = 2
	DefaultScaleUpAfter = 2 * time.Minute
	DefaultQueueLength  = 6
	DefaultCooldown     = 3 * time.Minute
	DefaultMinLifetime  = 10 * time.Minute
	DefaultIdleTimeout  = 10 * time.Minute
	DefaultBootTimeout  = 10 * time.Minute
	// DefaultBoot is the boot time assumed before any worker was measured: creation to join.
	DefaultBoot = 90 * time.Second
)

// Policy is an org's config with defaults applied and durations parsed (Policy of CloudConfig).
type Policy struct {
	MaxWorkers   int
	ScaleUpAfter time.Duration
	QueueLength  int
	Cooldown     time.Duration
	MinLifetime  time.Duration
}

// ProviderPolicy is a provider's generic settings, parsed.
type ProviderPolicy struct {
	Name        string
	Priority    int
	MaxWorkers  int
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
	p := Policy{MaxWorkers: cmp.Or(c.MaxWorkers, DefaultMaxWorkers), QueueLength: cmp.Or(c.QueueLength, DefaultQueueLength)}
	var err error
	if p.ScaleUpAfter, err = dur(c.ScaleUpAfter, DefaultScaleUpAfter, "scale_up_after"); err != nil {
		return p, err
	}
	if p.Cooldown, err = dur(c.Cooldown, DefaultCooldown, "cooldown"); err != nil {
		return p, err
	}
	if p.MinLifetime, err = dur(c.MinLifetime, DefaultMinLifetime, "min_lifetime"); err != nil {
		return p, err
	}
	if c.MaxWorkers < 0 || c.QueueLength < 0 {
		return p, fmt.Errorf("max_workers and queue_length must not be negative")
	}
	return p, nil
}

// ParseProvider applies the defaults to p, with offered the sizes its kind offers.
func ParseProvider(p api.CloudProvider, offered []Size, maxWorkers int) (ProviderPolicy, error) {
	pp := ProviderPolicy{Name: p.Name, Priority: p.Priority, MaxWorkers: cmp.Or(p.MaxWorkers, maxWorkers)}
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
	CPUs     float64
	Mem      int64
	Requires []string
	Waited   time.Duration // since it was queued
	// StartsIn is when the scheduler predicts it starts on a machine there is, from now; 0 when
	// it has no prediction.
	StartsIn time.Duration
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
	Jobs      int
	Free      Res
	IdleSince time.Time // zero while it runs a job, or has not joined
	Ending    bool      // its provider reclaims it soon
}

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
	LastScale time.Time     // the last scale-up
	Boot      time.Duration // expected creation-to-join time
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

// Decide plans from in. It reads no clock and keeps no state.
//
// Scale up: a queued job counts as demand when some provider could run it (its requires among
// the provider's labels, its cost within a size), it has waited scale_up_after (or queue_length
// such jobs wait), and the scheduler does not expect it to start on a machine there is sooner
// than a worker would boot. Demand first fills the room of workers that are starting or have
// room; the rest is packed onto new workers, each the smallest size that holds its jobs. No
// scale-up within cooldown of the last, nor past any cap.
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

	// Demand.
	runnable := func(n Need) bool {
		for _, p := range in.Providers {
			if canRun(p, n) {
				return true
			}
		}
		return false
	}
	var cands []Need
	for _, n := range in.Queue {
		if runnable(n) {
			cands = append(cands, n)
		}
	}
	burst := len(cands) >= in.Policy.QueueLength
	var demand []Need
	soon := 0
	for _, n := range cands {
		if !burst && n.Waited < in.Policy.ScaleUpAfter {
			continue
		}
		if n.StartsIn > 0 && n.StartsIn <= in.Boot {
			soon++ // a machine there is takes it before a worker could boot
			continue
		}
		demand = append(demand, n)
	}

	// Room of the workers there are: starting ones in full, joined ones what they have free.
	slices.SortStableFunc(demand, func(a, b Need) int { return cmp.Or(cmp.Compare(b.Mem, a.Mem), cmp.Compare(b.CPUs, a.CPUs)) })
	type bin struct {
		labels []string
		free   Res
	}
	var room []*bin
	live := map[string]int{}
	for _, w := range in.Workers {
		live[w.Provider]++
		switch w.State {
		case api.WorkerCreating, api.WorkerStarting:
			room = append(room, &bin{w.Labels, Res{w.CPUs, w.Mem}})
		case api.WorkerJoined:
			if !w.Ending {
				room = append(room, &bin{w.Labels, w.Free})
			}
		}
	}
	var unmet []Need
	for _, n := range demand {
		placed := false
		for _, b := range room {
			if hasAll(b.labels, n.Requires) && b.free.fits(n) {
				b.free.CPUs -= n.CPUs
				b.free.Mem -= n.Mem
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
		case w.State == api.WorkerJoined && w.Jobs == 0 && !w.IdleSince.IsZero() &&
			in.Now.Sub(w.IdleSince) >= idle && in.Now.Sub(w.Created) >= in.Policy.MinLifetime:
			wanted := false
			for _, n := range demand {
				if hasAll(w.Labels, n.Requires) && (Res{w.CPUs, w.Mem}).fits(n) {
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
		plan.Why = whyNoDemand(len(in.Queue), len(cands), len(demand), soon, in)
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
		for i := range order {
			p := &order[i]
			if live[p.Name] >= p.MaxWorkers || !canRun(*p, rest[0]) {
				continue
			}
			s := smallest(p.Sizes, []Need{rest[0]})
			if best == nil || p.Priority < best.Priority || p.Priority == best.Priority && cheaper(s, bestSize) {
				best, bestSize = p, s
			}
		}
		if best == nil {
			notes = append(notes, fmt.Sprintf("%s: every provider that could run it is at its max_workers", rest[0].ID))
			rest = rest[1:]
			continue
		}
		// Pack onto the largest size, then shrink to the smallest that holds what was packed.
		big := best.Sizes[len(best.Sizes)-1]
		free := Res{big.CPUs, big.Mem}
		var packed, left []Need
		for _, n := range rest {
			if canRun(*best, n) && free.fits(n) {
				free.CPUs -= n.CPUs
				free.Mem -= n.Mem
				packed = append(packed, n)
			} else {
				left = append(left, n)
			}
		}
		st := Start{Provider: best.Name, Size: smallest(best.Sizes, packed)}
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

func whyNoDemand(queued, cands, demand, soon int, in Input) string {
	switch {
	case queued == 0:
		return "no jobs wait"
	case cands == 0:
		return fmt.Sprintf("%s wait, none a cloud worker could run (labels or size)", jobs(queued))
	case demand == 0 && soon > 0:
		return fmt.Sprintf("%s wait; %d start on a machine sooner than a worker boots (%s)", jobs(cands), soon, in.Boot.Round(time.Second))
	case demand == 0:
		return fmt.Sprintf("%s wait, below scale_up_after (%s) and queue_length (%d)", jobs(cands), in.Policy.ScaleUpAfter, in.Policy.QueueLength)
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
	if !hasAll(p.Labels, n.Requires) {
		return false
	}
	big := p.Sizes[len(p.Sizes)-1]
	return Res{big.CPUs, big.Mem}.fits(n)
}

// smallest is the cheapest size (else the smallest) whose room holds all of ns; the largest if
// none does. sizes are smallest first.
func smallest(sizes []Size, ns []Need) Size {
	var need Res
	for _, n := range ns {
		need.CPUs += n.CPUs
		need.Mem += n.Mem
	}
	var best *Size
	for i, s := range sizes {
		if need.CPUs <= s.CPUs+1e-9 && need.Mem <= s.Mem && (best == nil || cheaper(s, *best)) {
			best = &sizes[i]
		}
	}
	if best == nil {
		return sizes[len(sizes)-1]
	}
	return *best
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
