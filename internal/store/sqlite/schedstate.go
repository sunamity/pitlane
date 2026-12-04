package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// warmWindow is how recently a machine must have run a project to count as warm for it.
const warmWindow = time.Hour

// snapshot is everything the scheduler decides from, loaded in one transaction.
type snapshot struct {
	st     *sched.State
	set    store.Sched
	views  map[string]*machineView
	est    map[string]*sched.Estimate // profile key -> estimate (nil: too few samples)
	queued map[string]queuedRow
}

type queuedRow struct {
	declared sched.Resources
	key      string
}

// loadSnapshot builds the scheduler's view of the org at t.now. waiting names the machines with
// an open lease poll.
func loadSnapshot(ctx context.Context, t querier, org string, now time.Time, waiting []string) (*snapshot, error) {
	st, err := settings(ctx, t, org)
	if err != nil {
		return nil, err
	}
	sn := &snapshot{set: store.SchedSettings(st), est: map[string]*sched.Estimate{}, queued: map[string]queuedRow{}}
	views, running, err := machineViews(ctx, t, org)
	if err != nil {
		return nil, err
	}
	sn.views = views
	state := &sched.State{Now: now, Classes: running.classes, Policy: sched.Policy{
		Limits:        sn.set.Limits,
		CPUOvercommit: sn.set.CPUOvercommit,
		PackWindow:    sn.set.PackWindow,
		HoldMax:       sn.set.HoldMax,
		StarveAfter:   sn.set.ReserveAfter, // until starve_after is its own setting
		ReserveAfter:  sn.set.ReserveAfter,
		PreemptAfter:  sn.set.PreemptAfter,
		Backfill:      sn.set.Backfill,
	}}

	// Queue.
	rows, err := t.QueryContext(ctx, `SELECT id, priority, seq, cpus, mem, class, requires, created_at, queued_at, project,
		profile_key, fair_key FROM jobs WHERE org = ? AND state = 'queued' ORDER BY priority DESC, seq`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var j sched.Job
		var requires, key string
		var created, queuedAt int64
		var declared sched.Resources
		if err := rows.Scan(&j.ID, &j.Priority, &j.Seq, &declared.CPUs, &declared.Mem, &j.Class, &requires, &created, &queuedAt,
			&j.Project, &key, &j.Fair); err != nil {
			rows.Close()
			return nil, err
		}
		j.Queued = fromMs(created)
		if queuedAt > 0 {
			j.Queued = fromMs(queuedAt)
		}
		j.Requires = fromJSON[[]string](requires)
		j.Need = declared
		state.Queue = append(state.Queue, j)
		sn.queued[j.ID] = queuedRow{declared: declared, key: key}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Estimates for every key queued or running.
	keys := map[string]bool{}
	for _, q := range sn.queued {
		keys[q.key] = true
	}
	for _, v := range views {
		for _, r := range v.running {
			keys[r.key] = true
		}
	}
	for key := range keys {
		e, err := estimate(ctx, t, org, key, sn.set)
		if err != nil {
			return nil, err
		}
		sn.est[key] = e
	}
	for i := range state.Queue {
		j := &state.Queue[i]
		q := sn.queued[j.ID]
		if e := sn.est[q.key]; e != nil {
			j.Need = sched.SchedCost(q.declared, e)
			j.Est, j.EstP90 = e.Duration, e.DurationP90
		}
	}

	// Warmth: which projects each machine ran within the warm window (running, or finished then).
	warm := map[string]map[string]bool{}
	rows, err = t.QueryContext(ctx, `SELECT machine, project FROM jobs WHERE org = ? AND state = 'running'
		UNION SELECT machine, project FROM jobs WHERE org = ? AND finished_at >= ? AND machine != ''`, org, org, ms(now.Add(-warmWindow)))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m, p string
		if err := rows.Scan(&m, &p); err != nil {
			rows.Close()
			return nil, err
		}
		if warm[m] == nil {
			warm[m] = map[string]bool{}
		}
		warm[m][p] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Machines with their running jobs.
	var uses []sched.Use
	for _, name := range slices.Sorted(mapsKeys(views)) {
		v := views[name]
		m := v.sched
		m.Online = now.Sub(v.api.LastSeen) < store.OnlineWindow
		m.Waiting = slices.Contains(waiting, name)
		m.Warm = warm[name]
		for _, r := range v.running {
			run := r.run
			if e := sn.est[r.key]; e != nil {
				run.Est, run.EstP90 = e.Duration, e.DurationP90
			}
			m.Running = append(m.Running, run)
			uses = append(uses, sched.Use{Key: r.fair, CPUs: run.Need.CPUs, Start: run.Started, Est: run.Est})
		}
		state.Machines = append(state.Machines, m)
	}

	// Fair share: each requester's decayed CPU-seconds of ended attempts (fair_usage), plus
	// its running jobs.
	if hl := sn.set.FairHalflife; hl > 0 {
		fair := sched.FairUsage(uses, now)
		rows, err := t.QueryContext(ctx, `SELECT key, value, at FROM fair_usage WHERE org = ?`, org)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var value float64
			var at int64
			if err := rows.Scan(&key, &value, &at); err != nil {
				rows.Close()
				return nil, err
			}
			fair[key] += sched.Decay(value, now.Sub(fromMs(at)), hl)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		state.Fair = fair
	}
	sn.st = state
	return sn, nil
}

func mapsKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// estimate learns a profile key's estimate from its last profile_window successful runs.
func estimate(ctx context.Context, q querier, org, key string, set store.Sched) (*sched.Estimate, error) {
	if set.ProfileWindow <= 0 || key == "" {
		return nil, nil
	}
	samples, err := profileSamples(ctx, q, org, key, set.ProfileWindow)
	if err != nil {
		return nil, err
	}
	e := sched.Learn(samples, set.MemoryHeadroom)
	if !e.Usable() {
		return nil, nil
	}
	return &e, nil
}

func profileSamples(ctx context.Context, q querier, org, key string, window int) ([]sched.Sample, error) {
	rows, err := q.QueryContext(ctx, `SELECT u_peak, u_cpu, u_ms FROM jobs WHERE org = ? AND profile_key = ? AND state = 'passed'
		AND u_samples > 0 ORDER BY finished_at DESC LIMIT ?`, org, key, window)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sched.Sample
	for rows.Next() {
		var s sched.Sample
		var durMs int64
		if err := rows.Scan(&s.PeakMem, &s.AvgCPUs, &durMs); err != nil {
			return nil, err
		}
		s.Duration = time.Duration(durMs) * time.Millisecond
		out = append(out, s)
	}
	return out, rows.Err()
}

func apiEstimate(e *sched.Estimate) *api.Estimate {
	if e == nil {
		return nil
	}
	return &api.Estimate{CPUs: e.CPUs, Memory: e.Mem, DurationS: e.Duration.Seconds(), DurationP90: e.DurationP90.Seconds(), Samples: e.Samples}
}

func apiResources(r sched.Resources) *api.Resources {
	return &api.Resources{CPUs: r.CPUs, Memory: r.Mem}
}

// annotate adds the scheduler's view to jobs: the scheduling cost and estimate of each, and for
// queued jobs why they wait and when they are predicted to start.
func annotate(ctx context.Context, q querier, org string, now time.Time, waiting []string, jobs []api.Job) error {
	if len(jobs) == 0 {
		return nil
	}
	st, err := settings(ctx, q, org)
	if err != nil {
		return err
	}
	set := store.SchedSettings(st)
	keys, err := profileKeys(ctx, q, org, jobs)
	if err != nil {
		return err
	}
	est := map[string]*sched.Estimate{}
	var sn *snapshot // loaded only when a queued job needs explaining
	var explain map[string]sched.Wait
	need := map[string]sched.Resources{}
	for i := range jobs {
		j := &jobs[i]
		key := keys[j.ID]
		e, ok := est[key]
		if !ok {
			if e, err = estimate(ctx, q, org, key, set); err != nil {
				return err
			}
			est[key] = e
		}
		j.Estimate = apiEstimate(e)
		if j.State != api.StateQueued {
			continue
		}
		if sn == nil {
			if sn, err = loadSnapshot(ctx, q, org, now, waiting); err != nil {
				return err
			}
			for _, qj := range sn.st.Queue {
				need[qj.ID] = qj.Need
			}
			explain = sn.st.Explain()
		}
		if n, ok := need[j.ID]; ok {
			j.SchedCost = apiResources(n)
		}
		if w, ok := explain[j.ID]; ok {
			j.WaitReason = w.Reason
			if !w.Start.IsZero() {
				at := w.Start.UTC()
				j.EstimatedStart = &at
			}
		}
	}
	return nil
}

// profileKeys returns each job's profile key.
func profileKeys(ctx context.Context, q querier, org string, jobs []api.Job) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(jobs); start += 500 {
		batch := jobs[start:min(start+500, len(jobs))]
		args := []any{org}
		for _, j := range batch {
			args = append(args, j.ID)
		}
		rows, err := q.QueryContext(ctx, `SELECT id, profile_key FROM jobs WHERE +org = ? AND id IN (`+placeholders(len(batch))+`)`, args...) // +org: look up by id
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, key string
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = key
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Profiles lists the learned usage of every project scope (and command) with measured runs.
func (s *Store) Profiles(ctx context.Context, org, project string) ([]api.Profile, error) {
	st, err := settings(ctx, s.db, org)
	if err != nil {
		return nil, err
	}
	set := store.SchedSettings(st)
	window := set.ProfileWindow
	if window <= 0 {
		window = store.DefaultProfileWindow // learning is off; still show what was measured
	}
	q := `SELECT profile_key, project, scope, MAX(seq) FROM jobs WHERE org = ? AND profile_key != '' AND u_samples > 0
		AND state = 'passed'`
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
		seq                 int64
	}
	var keys []keyRow
	for rows.Next() {
		var k keyRow
		if err := rows.Scan(&k.key, &k.project, &k.scope, &k.seq); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []api.Profile{}
	for _, k := range keys {
		var declared sched.Resources
		if err := s.db.QueryRowContext(ctx, `SELECT cpus, mem FROM jobs WHERE seq = ?`, k.seq).Scan(&declared.CPUs, &declared.Mem); err != nil {
			return nil, err
		}
		samples, err := profileSamples(ctx, s.db, org, k.key, window)
		if err != nil {
			return nil, err
		}
		p := api.Profile{Project: k.project, Scope: k.scope, Declared: api.Resources{CPUs: declared.CPUs, Memory: declared.Mem}}
		if _, hash, ok := strings.Cut(strings.TrimPrefix(k.key, k.project+"/"+k.scope), "/"); ok {
			p.CommandHash = hash
		}
		e := sched.Learn(samples, set.MemoryHeadroom)
		p.Estimate = *apiEstimate(&e)
		p.Active = e.Usable() && set.ProfileWindow > 0
		cost := declared
		if p.Active {
			cost = sched.SchedCost(declared, &e)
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
