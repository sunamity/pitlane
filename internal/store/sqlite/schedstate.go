package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// warmWindow is how recently a machine must have run a project to count as warm for it.
const warmWindow = time.Hour

// schedCache is what the store keeps per org between changes: the scheduler's inputs (until the
// next scheduling change), the learned estimates (until measured usage or the settings change),
// and when the preemption pass last found nothing to do.
type schedCache struct {
	base *base
	est  map[string]*sched.Estimate // profile key -> estimate; nil: too few samples
	// The preemption pass found nothing to do at preemptGen; nothing changes that before
	// preemptNext (zero: only a scheduling change).
	preemptGen  uint64
	preemptNext time.Time
	preemptIdle bool
}

// invalidate drops the cached inputs (and the estimates if learned). Called by a transaction
// that changed them, while it still holds the database's only connection.
func (s *Store) invalidate(learned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	for _, c := range s.cache {
		c.base = nil
		if learned {
			c.est = nil
		}
	}
}

// orgCache returns the org's cache entry; hold s.mu.
func (s *Store) orgCache(org string) *schedCache {
	c := s.cache[org]
	if c == nil {
		c = &schedCache{}
		s.cache[org] = c
	}
	return c
}

// base is the scheduler's inputs as loaded from the database: everything but what depends on
// the clock, the machines' last calls and the open lease polls. It is shared and never changed
// after it is built; state derives a fresh sched.State from it for each decision.
type base struct {
	settings api.Settings
	set      store.Sched
	views    map[string]*machineView
	queue    []sched.Job
	declared map[string]sched.Resources // queued job -> declared cost
	est      map[string]*sched.Estimate
	warm     map[string]map[string]time.Time         // machine -> project -> last finished (within warmWindow of loading)
	running  []sched.Use                             // running jobs, for fair share
	ended    map[string]fairRow                      // decayed usage of ended attempts
	holds    map[string]map[string]store.ReleaseHold // queued job -> machine -> release hold
}

type fairRow struct {
	value float64
	at    time.Time
}

// seenRow is a machine's state and last call, read fresh for every decision (calls are not
// scheduling changes, but they decide whether the machine is online).
type seenRow struct {
	state string
	last  time.Time
}

func machinesSeen(ctx context.Context, q querier, org string) (map[string]seenRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, state, last_seen FROM machines WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]seenRow{}
	for rows.Next() {
		var name string
		var r seenRow
		var last int64
		if err := rows.Scan(&name, &r.state, &last); err != nil {
			return nil, err
		}
		r.last = fromMs(last)
		out[name] = r
	}
	return out, rows.Err()
}

// offlineAt is when the first machine online now goes offline unless it calls again (zero: none
// online). Calls are not scheduling changes, so a decision that counted it re-decides then.
func offlineAt(seen map[string]seenRow, now time.Time) time.Time {
	var at time.Time
	for _, r := range seen {
		if t := r.last.Add(store.OnlineWindow); t.After(now) {
			at = earliest(at, t)
		}
	}
	return at
}

// earliest is the earlier of two times, zero meaning none.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// schedState is the scheduler's view of the org now: the cached inputs, the machines' last
// calls (seen, read now if nil), the open lease polls and the hosts' latest samples. hostStale
// is when the first of those samples goes stale (zero: none counts).
func (t *txn) schedState(ctx context.Context, org string, seen map[string]seenRow) (st *sched.State, b *base, hostStale time.Time, err error) {
	if seen == nil {
		if seen, err = machinesSeen(ctx, t, org); err != nil {
			return nil, nil, time.Time{}, err
		}
	}
	if b, err = t.base(ctx, org); err != nil {
		return nil, nil, time.Time{}, err
	}
	h := hostInput{away: t.s.ownerAway(org, t.now), sick: t.s.unhealthy(org, t.now)}
	// A disk sample going stale lets its machine take jobs again.
	h.disk, hostStale = t.s.diskShort(org, t.now, b.set.MinFreeDisk)
	hostStale = earliest(hostStale, b.quarantineEnds(t.now)) // a quarantine's trial is due then
	if b.set.HostMemory || b.set.QuietExtra != nil {
		var memStale time.Time
		if h.avail, h.load, memStale = t.s.hostMem(org, t.now); len(h.avail) > 0 {
			// Heartbeats change it without a scheduling change, so the cached inputs have it old.
			if h.memNow, err = runningMemNow(ctx, t, org); err != nil {
				return nil, nil, time.Time{}, err
			}
		}
		hostStale = earliest(hostStale, memStale)
	}
	st = b.state(t.now, seen, t.s.waiting(org), h)
	for i := range st.Queue { // the clone's jobs: the cached ones stay as loaded
		if hs := b.holds[st.Queue[i].ID]; len(hs) > 0 {
			st.Queue[i].Held = t.s.activeHolds(org, hs, b.views, b.settings, t.now)
		}
	}
	return st, b, hostStale, nil
}

// activeHolds is the machines a job is held from now (store.ReleaseHold): each still runs the
// version it handed the job back on, the hold is younger than store.ReleaseHoldMax, and an upgrade
// of it is still coming (agent_upgrades on, and UpgradeComing). Any other hold is over: the job
// may go to that machine again, and ends as an infrastructure error there if it still mismatches.
// Evaluated for every decision, so a change of the server's release or of a machine's rollout
// needs no scheduling change.
func (s *Store) activeHolds(org string, holds map[string]store.ReleaseHold, views map[string]*machineView, set api.Settings, now time.Time) []string {
	var out []string
	for _, m := range slices.Sorted(maps.Keys(holds)) {
		h, v := holds[m], views[m]
		switch {
		case v == nil, v.api.Version != h.Version, now.Sub(fromMs(h.Since)) >= store.ReleaseHoldMax,
			set.AgentUpgrades == "off", s.coming != nil && !s.coming(org, m, h.Version):
			continue
		}
		out = append(out, m)
	}
	return out
}

// hostInput is what the hosts' samples add to a decision: per machine with a fresh sample, the
// memory its host has available and its load (with the memory only), and what each running job
// uses now (fresh, by job id).
type hostInput struct {
	avail  map[string]int64
	load   map[string]float64
	memNow map[string]int64
	away   map[string]bool            // the owner does not let it take jobs now
	disk   map[string]sched.DiskShort // its disk for jobs is below min_free_disk
	sick   map[string]string          // its container runtime does not work: why
}

// apply sets m's host memory and its running jobs' current memory, and takes it offline while
// its owner does not let it work or its disk is below the floor.
func (h hostInput) apply(m *sched.Machine) {
	if h.away[m.Name] {
		m.Online = false
	}
	if d, ok := h.disk[m.Name]; ok && m.Online {
		m.Online, m.DiskShort = false, &d
	}
	if why := h.sick[m.Name]; why != "" && m.Online {
		m.Online, m.Held = false, m.Name+" is unhealthy: "+why
	}
	avail, ok := h.avail[m.Name]
	if !ok {
		return
	}
	m.HostMem = &avail
	if l, ok := h.load[m.Name]; ok {
		m.HostLoad1 = &l
	}
	m.Running = slices.Clone(m.Running) // the cached one is shared
	for i := range m.Running {
		if n, ok := h.memNow[m.Running[i].ID]; ok {
			m.Running[i].MemNow = n
		}
	}
}

// runningMemNow is what each running job of the org was last measured to use.
func runningMemNow(ctx context.Context, q querier, org string) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, mem_now FROM jobs WHERE org = ? AND state = 'running'`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// state derives the scheduler's State at now.
func (b *base) state(now time.Time, seen map[string]seenRow, waiting []string, host hostInput) *sched.State {
	st := &sched.State{Now: now, Policy: b.set.Policy, Queue: slices.Clone(b.queue)}
	for _, name := range slices.Sorted(maps.Keys(b.views)) {
		m := b.views[name].sched // a copy; its Running slice is shared and never changed
		if r, ok := seen[name]; ok {
			m.State = r.state
			m.Online = now.Sub(r.last) < store.OnlineWindow
		}
		host.apply(&m)
		b.views[name].quar.apply(&m, now)
		m.Waiting = slices.Contains(waiting, name)
		m.Warm = map[string]bool{}
		if d := b.views[name].disk; d != "" { // a cloud worker booted from d's prepared disk
			m.Warm[d] = true
		}
		for p, at := range b.warm[name] {
			if now.Sub(at) < warmWindow {
				m.Warm[p] = true
			}
		}
		for _, r := range m.Running {
			m.Warm[r.Project] = true
		}
		st.Machines = append(st.Machines, m)
	}
	if hl := b.set.FairHalflife; hl > 0 {
		st.Fair = sched.FairUsage(b.running, now)
		for k, r := range b.ended {
			st.Fair[k] += sched.Decay(r.value, now.Sub(r.at), hl)
		}
	}
	return st
}

// base returns the org's scheduler inputs, from the cache or loaded now.
func (t *txn) base(ctx context.Context, org string) (*base, error) {
	t.s.mu.Lock()
	b, gen := t.s.orgCache(org).base, t.s.gen
	t.s.mu.Unlock()
	if b != nil {
		return b, nil
	}
	b, err := t.loadBase(ctx, org)
	if err != nil {
		return nil, err
	}
	t.s.mu.Lock()
	if t.s.gen == gen {
		t.s.orgCache(org).base = b
	}
	t.s.mu.Unlock()
	return b, nil
}

func (t *txn) loadBase(ctx context.Context, org string) (*base, error) {
	st, err := settings(ctx, t, org)
	if err != nil {
		return nil, err
	}
	b := &base{settings: st, set: store.SchedSettings(st), declared: map[string]sched.Resources{},
		warm: map[string]map[string]time.Time{}, ended: map[string]fairRow{}}
	if b.set.OverflowAfter, err = overflowAfter(ctx, t, org); err != nil {
		return nil, err
	}
	views, err := machineViews(ctx, t, org)
	if err != nil {
		return nil, err
	}
	b.views = views

	// Queue.
	keyOf := map[string]string{}
	atDeclared := map[string]bool{} // killed for memory below the declared limit: declared memory from now on
	rows, err := t.QueryContext(ctx, `SELECT id, priority, seq, cpus, mem, class, requires, queued_at, project, profile_key,
		fair_key, COALESCE(json_extract(spec, '$.timeout_s'), 0), oom_retries > 0, infra_excluded, release_holds, pin, waited_ms FROM jobs WHERE org = ? AND state = 'queued'
		ORDER BY priority DESC, seq`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var j sched.Job
		var requires, key, excluded, holds string
		var queued, timeout, waited int64
		var oom bool
		if err := rows.Scan(&j.ID, &j.Priority, &j.Seq, &j.Need.CPUs, &j.Need.Mem, &j.Class, &requires, &queued, &j.Project,
			&key, &j.Fair, &timeout, &oom, &excluded, &holds, &j.Pin, &waited); err != nil {
			rows.Close()
			return nil, err
		}
		j.Queued, j.Requires, j.Timeout = fromMs(queued), fromJSON[[]string](requires), time.Duration(timeout)*time.Second
		j.Waited = time.Duration(waited) * time.Millisecond
		j.Exclude = fromJSON[[]string](excluded)
		if h := fromJSON[map[string]store.ReleaseHold](holds); len(h) > 0 {
			if b.holds == nil {
				b.holds = map[string]map[string]store.ReleaseHold{}
			}
			b.holds[j.ID] = h
		}
		b.queue = append(b.queue, j)
		b.declared[j.ID], keyOf[j.ID], atDeclared[j.ID] = j.Need, key, oom
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Estimates for every key queued or running.
	keys := slices.Collect(maps.Values(keyOf))
	for _, v := range views {
		for _, r := range v.running {
			keys = append(keys, r.key)
		}
	}
	if b.est, err = t.s.estimates(ctx, t, org, b.set, keys); err != nil {
		return nil, err
	}
	for i := range b.queue {
		j := &b.queue[i]
		if e := b.est[keyOf[j.ID]]; e != nil {
			j.Need = sched.SchedCost(j.Need, e)
			j.Est, j.EstP90 = e.Duration, e.DurationP90
		}
		if atDeclared[j.ID] {
			j.Need.Mem = b.declared[j.ID].Mem
		}
	}
	for _, v := range views {
		for _, row := range v.running {
			r := row.run
			if e := b.est[row.key]; e != nil {
				r.Est, r.EstP90 = e.Duration, e.DurationP90
			}
			v.sched.Running = append(v.sched.Running, r)
			b.running = append(b.running, sched.Use{Key: row.fair, CPUs: r.Need.CPUs, Start: r.Started, Est: r.Est})
		}
	}

	// Warmth: the projects each machine finished lately (running ones are added per decision).
	rows, err = t.QueryContext(ctx, `SELECT machine, project, MAX(finished_at) FROM jobs WHERE org = ? AND finished_at >= ?
		AND machine != '' GROUP BY machine, project`, org, ms(t.now.Add(-warmWindow)))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m, p string
		var at int64
		if err := rows.Scan(&m, &p, &at); err != nil {
			rows.Close()
			return nil, err
		}
		if b.warm[m] == nil {
			b.warm[m] = map[string]time.Time{}
		}
		b.warm[m][p] = fromMs(at)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Fair share: each requester's decayed CPU-seconds of ended attempts.
	if b.set.FairHalflife > 0 {
		rows, err := t.QueryContext(ctx, `SELECT key, value, at FROM fair_usage WHERE org = ?`, org)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var r fairRow
			var at int64
			if err := rows.Scan(&key, &r.value, &at); err != nil {
				rows.Close()
				return nil, err
			}
			r.at = fromMs(at)
			b.ended[key] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// estimates returns the learned estimate of each key (nil: learning off or too few samples),
// from the org's cache, loading the missing keys' windows in one query.
func (s *Store) estimates(ctx context.Context, q querier, org string, set store.Sched, keys []string) (map[string]*sched.Estimate, error) {
	out := map[string]*sched.Estimate{}
	if !set.Learning() {
		return out, nil
	}
	s.mu.Lock()
	cached, gen := s.orgCache(org).est, s.gen
	var missing []string
	for _, k := range keys {
		if k == "" {
			continue
		}
		if e, ok := cached[k]; ok {
			out[k] = e
		} else if !slices.Contains(missing, k) {
			missing = append(missing, k)
		}
	}
	s.mu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	samples, err := samplesByKey(ctx, q, org, missing, set.ProfileWindow)
	if err != nil {
		return nil, err
	}
	for _, k := range missing {
		out[k] = nil
		if e := sched.Learn(samples[k], set.MemoryHeadroom); e.Usable() {
			out[k] = &e
		}
	}
	s.mu.Lock()
	if s.gen == gen {
		c := s.orgCache(org)
		if c.est == nil {
			c.est = map[string]*sched.Estimate{}
		}
		for _, k := range missing {
			c.est[k] = out[k]
		}
	}
	s.mu.Unlock()
	return out, nil
}

// profileRuns is the predicate of the runs profiles learn from (it matches the partial indexes
// jobs_profile_runs and jobs_profile_samples): measured runs that passed or failed. Failed ones
// count for memory only.
const profileRuns = `u_samples > 0 AND state IN ('passed', 'failed')`

// samplesByKey returns the last window measured runs (passed or failed) of each key, in one
// query. It reads only the covering index jobs_profile_samples, not every run's row.
// samplesQuery reads the newest window (its last argument) runs of each of keys profile keys.
func samplesQuery(keys int) string {
	return `SELECT profile_key, u_peak, u_cpu, u_p95, u_ms, failed FROM (
			SELECT profile_key, u_peak, u_cpu, u_p95, u_ms, state = 'failed' AS failed,
				ROW_NUMBER() OVER (PARTITION BY profile_key ORDER BY finished_at DESC) AS n
			FROM jobs INDEXED BY jobs_profile_samples WHERE org = ? AND ` + profileRuns + ` AND profile_key IN (` + placeholders(keys) + `)
		) WHERE n <= ?`
}

func samplesByKey(ctx context.Context, q querier, org string, keys []string, window int) (map[string][]sched.Sample, error) {
	out := map[string][]sched.Sample{}
	for start := 0; start < len(keys); start += 500 {
		batch := keys[start:min(start+500, len(keys))]
		args := []any{org}
		for _, k := range batch {
			args = append(args, k)
		}
		args = append(args, window)
		rows, err := q.QueryContext(ctx, samplesQuery(len(batch)), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var s sched.Sample
			var durMs int64
			if err := rows.Scan(&key, &s.PeakMem, &s.AvgCPUs, &s.P95CPUs, &durMs, &s.Failed); err != nil {
				rows.Close()
				return nil, err
			}
			s.Duration = time.Duration(durMs) * time.Millisecond
			out[key] = append(out[key], s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func apiEstimate(e *sched.Estimate) *api.Estimate {
	if e == nil {
		return nil
	}
	return &api.Estimate{CPUs: e.CPUs, Memory: e.Mem, DurationS: e.Duration.Seconds(), DurationP90: e.DurationP90.Seconds(),
		Samples: e.Samples, Passed: e.Passed}
}

func apiResources(r sched.Resources) *api.Resources {
	return &api.Resources{CPUs: r.CPUs, Memory: r.Mem}
}

// Annotate adds the scheduler's view to jobs: the learned estimate of each, and for queued jobs
// their scheduling cost, why they wait and when they are predicted to start.
func (s *Store) Annotate(ctx context.Context, org string, jobs []api.Job) error {
	if len(jobs) == 0 {
		return nil
	}
	return s.tx(ctx, func(t *txn) error {
		var keys []string
		queued := false
		for _, j := range jobs {
			keys = append(keys, j.ProfileKey)
			queued = queued || j.State == api.StateQueued
		}
		var st *sched.State
		var set store.Sched
		if queued {
			var b *base
			var err error
			if st, b, _, err = t.schedState(ctx, org, nil); err != nil {
				return err
			}
			set = b.set
		} else {
			raw, err := settings(ctx, t, org)
			if err != nil {
				return err
			}
			set = store.SchedSettings(raw)
		}
		est, err := s.estimates(ctx, t, org, set, keys)
		if err != nil {
			return err
		}
		var explain map[string]sched.Wait
		var overflow map[string]time.Duration
		need := map[string]sched.Resources{}
		if st != nil {
			explain, overflow = st.Explain(), st.Overflow()
			for _, q := range st.Queue {
				need[q.ID] = q.Need
			}
		}
		for i := range jobs {
			j := &jobs[i]
			j.Estimate = apiEstimate(est[j.ProfileKey])
			if j.State != api.StateQueued {
				continue
			}
			if n, ok := need[j.ID]; ok {
				j.SchedCost = apiResources(n)
			}
			if d, ok := overflow[j.ID]; ok {
				j.Overflow, j.OwnWaitS = true, max(d, 0).Seconds()
			}
			if w, ok := explain[j.ID]; ok {
				j.WaitReason = w.Reason
				if !w.Start.IsZero() {
					at := w.Start.UTC()
					j.EstimatedStart, j.EstimatedMachine = &at, w.Machine
				}
			}
		}
		return nil
	})
}

// Profiles lists the learned usage of every project scope (and command) with measured runs.
func (s *Store) Profiles(ctx context.Context, org, project string) ([]api.Profile, error) {
	st, err := settings(ctx, s.db, org)
	if err != nil {
		return nil, err
	}
	set := store.SchedSettings(st)
	window := set.ProfileWindow
	if !set.Learning() {
		window = store.DefaultProfileWindow // learning is off; still show what was measured
	}
	// The declared cost is the latest run's (MAX(seq) picks the row the bare columns come from).
	q := `SELECT profile_key, project, scope, MAX(seq), cpus, mem FROM jobs WHERE org = ? AND profile_key != ''
		AND ` + profileRuns
	args := []any{org}
	if project != "" {
		q += ` AND project = ?`
		args = append(args, project)
	}
	rows, err := s.db.QueryContext(ctx, q+` GROUP BY profile_key ORDER BY profile_key`, args...)
	if err != nil {
		return nil, err
	}
	type keyRow struct {
		key, project, scope string
		declared            sched.Resources
	}
	var keys []keyRow
	var names []string
	for rows.Next() {
		var k keyRow
		var seq int64
		if err := rows.Scan(&k.key, &k.project, &k.scope, &seq, &k.declared.CPUs, &k.declared.Mem); err != nil {
			rows.Close()
			return nil, err
		}
		keys, names = append(keys, k), append(names, k.key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	samples, err := samplesByKey(ctx, s.db, org, names, window)
	if err != nil {
		return nil, err
	}
	out := []api.Profile{}
	for _, k := range keys {
		p := api.Profile{Project: k.project, Scope: k.scope, Declared: api.Resources{CPUs: k.declared.CPUs, Memory: k.declared.Mem}}
		rest := strings.TrimPrefix(k.key, k.project+"/"+k.scope)
		if cut, n, ok := strings.Cut(rest, "#"); ok {
			rest, p.Shards = cut, atoi(n)
		}
		if _, hash, ok := strings.Cut(rest, "/"); ok {
			p.CommandHash = hash
		}
		e := sched.Learn(samples[k.key], set.MemoryHeadroom)
		p.Estimate = *apiEstimate(&e)
		p.Active = e.Usable() && set.Learning()
		cost := k.declared
		if p.Active {
			cost = sched.SchedCost(k.declared, &e)
		}
		p.SchedCost = api.Resources{CPUs: cost.CPUs, Memory: cost.Mem}
		out = append(out, p)
	}
	return out, nil
}

// chargeFair adds an ending attempt's CPU-seconds (scheduling cost x run time) to its
// requester's decayed usage. Call it while the job is still running.
func (t *txn) chargeFair(ctx context.Context, id string) error {
	var org, key, state string
	var schedCPUs, cpus float64
	var started sql.NullInt64
	if err := t.QueryRowContext(ctx, `SELECT org, fair_key, sched_cpus, cpus, started_at, state FROM jobs WHERE id = ?`, id).
		Scan(&org, &key, &schedCPUs, &cpus, &started, &state); err != nil {
		return err
	}
	if state != api.StateRunning || !started.Valid || key == "" {
		return nil
	}
	st, err := settings(ctx, t, org)
	if err != nil {
		return err
	}
	hl := store.SchedSettings(st).FairHalflife
	if hl <= 0 {
		return nil
	}
	if schedCPUs > 0 {
		cpus = schedCPUs
	}
	add := cpus * max(t.now.Sub(fromMs(started.Int64)), 0).Seconds()
	var value float64
	var at int64
	err = t.QueryRowContext(ctx, `SELECT value, at FROM fair_usage WHERE org = ? AND key = ?`, org, key).Scan(&value, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		value = sched.Decay(value, t.now.Sub(fromMs(at)), hl)
	}
	_, err = t.ExecContext(ctx, `INSERT INTO fair_usage (org, key, value, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (org, key) DO UPDATE SET value = excluded.value, at = excluded.at`, org, key, value+add, ms(t.now))
	return err
}
