package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

const jobCols = `id, org, seq, project, scope, commit_sha, project_ver, spec, labels, priority, dedupe_key, handoff,
	state, attempt, machine, exit_code, reason, submitted_by, created_at, started_at, finished_at, stop,
	preemptible, preemptions, sched_cpus, sched_mem, usage, profile_key, oom_retries,
	title, description, branch, repo, phase, image, group_id, shard, shards, fingerprint, cached_from, infra_retries, infra_excluded, flaky, pin`

func scanJob(sc interface{ Scan(...any) error }) (api.Job, error) {
	var j api.Job
	var spec, labels, stop, usage, image, excluded string
	var exit, started, finished sql.NullInt64
	var created, schedMem int64
	var schedCPUs float64
	err := sc.Scan(&j.ID, &j.Org, &j.Seq, &j.Project, &j.Scope, &j.Commit, &j.ProjectVer, &spec, &labels, &j.Priority,
		&j.DedupeKey, &j.Handoff, &j.State, &j.Attempt, &j.Machine, &exit, &j.Reason, &j.SubmittedBy, &created,
		&started, &finished, &stop, &j.Preemptible, &j.Preemptions, &schedCPUs, &schedMem, &usage, &j.ProfileKey, &j.OOMRetries, &j.Title, &j.Description, &j.Branch, &j.Repo, &j.Phase, &image, &j.Group, &j.Shard, &j.Shards, &j.Fingerprint, &j.CachedFrom, &j.InfraRetries, &excluded, &j.Flaky, &j.Pin)
	if err != nil {
		return j, err
	}
	j.CancelReq, j.PreemptReq = stop == sched.StopCancel, stop == sched.StopPreempt
	j.InfraExcluded = fromJSON[[]string](excluded)
	if schedCPUs > 0 {
		j.SchedCost = &api.Resources{CPUs: schedCPUs, Memory: schedMem}
	}
	if usage != "" {
		u := fromJSON[api.JobUsage](usage)
		j.Usage = &u
	}
	if image != "" {
		im := fromJSON[api.JobImage](image)
		j.Image = &im
	}
	j.Spec, j.Labels = fromJSON[api.JobSpec](spec), fromJSON[map[string]string](labels)
	if j.Labels == nil {
		j.Labels = map[string]string{}
	}
	if exit.Valid {
		code := int(exit.Int64)
		j.ExitCode = &code
	}
	j.CreatedAt, j.StartedAt, j.FinishedAt = fromMs(created), fromNullMs(started), fromNullMs(finished)
	return j, nil
}

func getJob(ctx context.Context, q querier, org, id string) (api.Job, error) {
	j, err := scanJob(q.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE org = ? AND id = ?`, org, id))
	if errors.Is(err, sql.ErrNoRows) {
		return j, notFound("job", id, "jobs.list")
	}
	return j, err
}

func (s *Store) Job(ctx context.Context, org, id string) (api.Job, error) {
	return getJob(ctx, s.db, org, id)
}

func (s *Store) JobState(ctx context.Context, org, id string) (string, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM jobs WHERE org = ? AND id = ?`, org, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound("job", id, "jobs.list")
	}
	return state, err
}

func (s *Store) ReadLog(ctx context.Context, org, id string, offset, max int64) ([]byte, api.Job, int64, error) {
	var j api.Job
	var size int64
	err := s.tx(ctx, func(t *txn) error {
		var err error
		if j, err = getJob(ctx, t, org, id); err != nil {
			return err
		}
		return t.QueryRowContext(ctx, `SELECT log_size FROM jobs WHERE id = ?`, id).Scan(&size)
	})
	if err != nil {
		return nil, j, 0, err
	}
	b, size, err := s.readLogFile(org, id, offset, max, size)
	return b, j, size, err
}

func (s *Store) Outputs(ctx context.Context, org, id string) (map[string][]byte, error) {
	var out string
	err := s.db.QueryRowContext(ctx, `SELECT outputs FROM jobs WHERE org = ? AND id = ?`, org, id).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("job", id, "jobs.list")
	}
	m := fromJSON[map[string][]byte](out)
	if m == nil {
		m = map[string][]byte{}
	}
	return m, err
}

func (s *Store) Jobs(ctx context.Context, org string, f api.JobFilter) ([]api.Job, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	return selectJobs(ctx, s.db, org, f, limit)
}

// selectJobs returns matching jobs newest first; limit <= 0 means all.
//
// It reads in two steps, because most of jobCols sits after outputs in the row (added by
// migrations): reading such a column walks the row's whole outputs, tens of MiB for a job with
// large outputs. First the matching seqs, newest first, from indexes and the columns before
// outputs (labels for a label filter), limited in SQL; then the full rows of only those. The
// second step applies the filter again: outside a transaction a job may change in between.
func selectJobs(ctx context.Context, q querier, org string, f api.JobFilter, limit int) ([]api.Job, error) {
	where, args := jobFilterWhere(org, f)
	cols := `seq`
	if len(f.Labels) > 0 {
		cols += `, labels`
	}
	query := `SELECT ` + cols + ` FROM jobs WHERE ` + where + ` ORDER BY seq DESC`
	first := args
	if limit > 0 && len(f.Labels) == 0 {
		query += ` LIMIT ?`
		first = append(slices.Clip(args), limit)
	}
	seqs, err := matchingSeqs(ctx, q, query, first, f.Labels, limit)
	if err != nil || len(seqs) == 0 {
		return []api.Job{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE seq IN (SELECT value FROM json_each(?)) AND `+where+`
		ORDER BY seq DESC`, append([]any{toJSON(seqs)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]api.Job, 0, len(seqs))
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		if labelsMatch(j.Labels, f.Labels) {
			out = append(out, j)
		}
	}
	return out, rows.Err()
}

// jobFilterWhere is the SQL condition of f's org, states, project and pin (not its labels),
// with its arguments.
func jobFilterWhere(org string, f api.JobFilter) (string, []any) {
	where := `org = ?`
	args := []any{org}
	if len(f.States) > 0 {
		where += ` AND state IN (` + placeholders(len(f.States)) + `)`
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	if f.Project != "" {
		where += ` AND project = ?`
		args = append(args, f.Project)
	}
	if f.Before > 0 {
		where += ` AND seq < ?`
		args = append(args, f.Before)
	}
	if f.Pin != "" {
		where += ` AND pin = ? AND pin != ''` // the second term lets the jobs_pin index answer it
		args = append(args, f.Pin)
	}
	return where, args
}

// matchingSeqs runs selectJobs' first query: seqs newest first, and with want, only those whose
// labels match, at most limit (<= 0: all).
func matchingSeqs(ctx context.Context, q querier, query string, args []any, want map[string]string, limit int) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() && (limit <= 0 || len(seqs) < limit) {
		var seq int64
		if len(want) == 0 {
			if err := rows.Scan(&seq); err != nil {
				return nil, err
			}
		} else {
			var labels string
			if err := rows.Scan(&seq, &labels); err != nil {
				return nil, err
			}
			if !labelsMatch(fromJSON[map[string]string](labels), want) {
				continue
			}
		}
		seqs = append(seqs, seq)
	}
	return seqs, rows.Err()
}

func (s *Store) JobStats(ctx context.Context, org string, f api.JobFilter, since time.Time) (api.JobStats, error) {
	st := api.JobStats{Counts: map[string]int{}, Finished: map[string]int{}, Since: since.UTC()}
	for _, state := range api.AllStates {
		st.Counts[state] = 0
	}
	start := since.UTC().Truncate(time.Hour)
	now := s.now()
	for h := start; h.Before(now) || h.Equal(start); h = h.Add(time.Hour) {
		st.Hourly = append(st.Hourly, api.HourStat{Hour: h})
	}
	query := `SELECT state, labels, finished_at FROM jobs WHERE org = ?`
	args := []any{org}
	if f.Project != "" {
		query += ` AND project = ?`
		args = append(args, f.Project)
	}
	if len(f.Labels) == 0 {
		// Without a label filter, count in SQL and only read the window's finished jobs.
		q := `SELECT state, COUNT(*) FROM jobs WHERE org = ?`
		if f.Project != "" {
			q += ` AND project = ?`
		}
		rows, err := s.db.QueryContext(ctx, q+` GROUP BY state`, args...)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var state string
			var n int
			if err := rows.Scan(&state, &n); err != nil {
				rows.Close()
				return st, err
			}
			st.Counts[state] += n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, err
		}
		query += ` AND finished_at >= ?`
		args = append(args, ms(since))
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, labels string
		var finished sql.NullInt64
		if err := rows.Scan(&state, &labels, &finished); err != nil {
			return st, err
		}
		if len(f.Labels) > 0 {
			if !labelsMatch(fromJSON[map[string]string](labels), f.Labels) {
				continue
			}
			st.Counts[state]++
		}
		if !finished.Valid || finished.Int64 < ms(since) {
			continue
		}
		st.Finished[state]++
		i := int(fromMs(finished.Int64).Sub(start) / time.Hour)
		if i < 0 || i >= len(st.Hourly) {
			continue
		}
		switch state {
		case api.StatePassed:
			st.Hourly[i].Passed++
		case api.StateFailed:
			st.Hourly[i].Failed++
		default:
			st.Hourly[i].Other++
		}
	}
	return st, rows.Err()
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (s *Store) Submit(ctx context.Context, org string, sub store.Submission) (api.SubmitResult, error) {
	var res api.SubmitResult
	err := s.tx(ctx, func(t *txn) error {
		var err error
		res, err = t.submit(ctx, org, sub)
		return err
	})
	return res, err
}

// pinTarget refuses a pin to anything but an image build whose machine has joined: the org's
// cloud record of that name, a bake, joined. No job is pinned to a machine that may take other
// work, nor to one that is going: once its record drains, a build's remove cancels its pinned
// jobs, and none comes after.
func (t *txn) pinTarget(ctx context.Context, org, name string) error {
	w, err := t.cloudWorker(ctx, org, name)
	switch {
	case api.IsCode(err, api.CodeNotFound):
		return api.E(api.CodeBadRequest, "", "no cloud worker %s to pin a job to", name)
	case err != nil:
		return err
	case !w.Bake:
		return api.E(api.CodeBadRequest, "", "cloud worker %s is no image build: a job is pinned only to one", name)
	case w.State != api.WorkerJoined:
		return api.E(api.CodeBadRequest, "", "cloud worker %s is %s: a job is pinned only to a build whose machine joined", name, w.State)
	}
	return nil
}

func (t *txn) submit(ctx context.Context, org string, sub store.Submission) (api.SubmitResult, error) {
	req := sub.Request
	if req.RequestID != "" {
		var id string
		var joined bool
		err := t.QueryRowContext(ctx, `SELECT job_id, joined FROM requests WHERE org = ? AND token = ? AND request_id = ?`,
			org, sub.Actor, req.RequestID).Scan(&id, &joined)
		if err == nil {
			if api.IsGroupID(id) {
				g, err := getGroup(ctx, t, org, id)
				return api.SubmitResult{Group: &g, Joined: joined}, err
			}
			j, err := getJob(ctx, t, org, id)
			return api.SubmitResult{Job: j, Joined: joined}, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return api.SubmitResult{}, err
		}
	}
	if !store.ValidCommit(req.Commit) {
		return api.SubmitResult{}, api.E(api.CodeBadRequest, "pass the full commit hash (git rev-parse HEAD)", "commit %q is not a full object name", req.Commit)
	}
	text, err := store.JobContext(req)
	if err != nil {
		return api.SubmitResult{}, err
	}
	p, ok, err := currentProject(ctx, t, org, req.Project)
	if err != nil {
		return api.SubmitResult{}, err
	}
	if !ok {
		return api.SubmitResult{}, unknownProject(req.Project)
	}
	spec, key, err := store.Resolve(p, req, sub.Images)
	if err != nil {
		return api.SubmitResult{}, err
	}
	spec.Snapshots = store.SnapshotAccess(p, req.Scope, sub.Snapshot)
	if sub.Pin != "" {
		if err := t.pinTarget(ctx, org, sub.Pin); err != nil {
			return api.SubmitResult{}, err
		}
		key = "" // its own job: it joins no other, and no other joins it
	}

	if n, err := store.ShardCount(p.Spec.Scopes[req.Scope], req.Shards); err != nil {
		return api.SubmitResult{}, err
	} else if n >= 2 && sub.Pin != "" {
		return api.SubmitResult{}, api.E(api.CodeBadRequest, "", "a job pinned to a machine has no shards")
	} else if n >= 2 {
		return t.submitGroup(ctx, org, sub, p, spec, key, text, n)
	}

	row := newJob{key: key, handoff: req.Handoff, profile: store.ProfileKey(req.Project, req.Scope, req.Command),
		fingerprint: store.Fingerprint(p, req.Scope, sub.Tree, spec, 0, 0), supersede: store.SupersedeKey(sub.Actor, req)}
	if sub.Pin != "" {
		row.fingerprint = "" // it reuses no result, and none reuses its
		row.supersede = ""   // it cancels no job, and none cancels it
	}
	ttl, err := t.cacheTTL(ctx, org, req.NoCache)
	if err != nil {
		return api.SubmitResult{}, err
	}
	src, err := t.cacheSource(ctx, org, row.fingerprint, ttl)
	if err != nil {
		return api.SubmitResult{}, err
	}
	if src.ID == "" {
		res, found, err := t.findActive(ctx, org, key)
		if err == nil && found && otherSubmitter(res.Job.SubmittedBy, res.Job.Labels, sub) {
			_, err = t.ExecContext(ctx, `UPDATE jobs SET shared = 1 WHERE id = ?`, res.Job.ID)
		}
		if err != nil || found {
			if err == nil {
				res.Superseded, err = t.supersede(ctx, org, sub.Actor, row.supersede, res.Job.ID, "")
			}
			if err == nil {
				err = t.remember(ctx, org, sub, res)
			}
			return res, err
		}
		if req.IfIdle {
			idle, err := t.idleMachineFits(ctx, org, spec, req)
			if err != nil {
				return res, err
			}
			if !idle {
				return res, api.E(api.CodeNoIdleMachine, "machines.list", "no waiting machine can take %s/%s now", req.Project, req.Scope)
			}
		}
		if err := t.wantImages(ctx, org, spec); err != nil {
			return res, err
		}
	}
	id, err := t.addJob(ctx, org, sub, p, spec, text, row, src)
	if err != nil {
		return api.SubmitResult{}, err
	}
	j, err := getJob(ctx, t, org, id)
	if err != nil {
		return api.SubmitResult{}, err
	}
	res := api.SubmitResult{Job: j}
	if res.Superseded, err = t.supersede(ctx, org, sub.Actor, row.supersede, j.ID, ""); err != nil {
		return res, err
	}
	return res, t.remember(ctx, org, sub, res)
}

// otherSubmitter reports whether sub comes from someone else than the job's first submitter:
// another token, or another agent session. Their join makes the job shared.
func otherSubmitter(submittedBy string, labels map[string]string, sub store.Submission) bool {
	return !api.SameSubmitter(submittedBy, sub.Actor) || labels[api.LabelSession] != sub.Request.Labels[api.LabelSession]
}

// supersedeQuery reads the queued jobs with a supersede key, by its index (see groupJobsQuery).
const supersedeQuery = `SELECT ` + jobCols + ` FROM jobs WHERE org = ? AND supersede_key = ? AND supersede_key != ''
	AND state = 'queued' AND stop != 'cancel' AND shared = 0 AND id != ? AND (? = '' OR group_id != ?) ORDER BY seq`

// supersede cancels the queued jobs with the supersede key (store.SupersedeKey), except keepJob
// and the shards of keepGroup: the submission that replaces them. Running jobs finish, and so do
// jobs another submission joined (shared): someone else waits for those. It returns the ids it
// cancelled.
func (t *txn) supersede(ctx context.Context, org, actor, key, keepJob, keepGroup string) ([]string, error) {
	if key == "" {
		return nil, nil
	}
	rows, err := t.QueryContext(ctx, supersedeQuery, org, key, keepJob, keepGroup, keepGroup)
	if err != nil {
		return nil, err
	}
	var old []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		old = append(old, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	by := keepJob
	if keepGroup != "" {
		by = keepGroup
	}
	var ids []string
	for _, j := range old {
		if err := t.finish(ctx, j, api.StateCancelled, nil, "superseded by "+by, actor); err != nil {
			return nil, err
		}
		ids = append(ids, j.ID)
	}
	return ids, nil
}

// activeJobQuery reads the queued or running job with a dedupe key, by its index (see
// groupJobsQuery).
const activeJobQuery = `SELECT ` + jobCols + ` FROM jobs WHERE org = ? AND dedupe_key = ? AND dedupe_key != ''
	AND state IN ('queued', 'running') AND stop != 'cancel' ORDER BY seq LIMIT 1`

// findActive returns the queued or running job with the dedupe key, if any. A job that is being
// cancelled is not joined.
func (t *txn) findActive(ctx context.Context, org, key string) (api.SubmitResult, bool, error) {
	if key == "" {
		return api.SubmitResult{}, false, nil
	}
	j, err := scanJob(t.QueryRowContext(ctx, activeJobQuery, org, key))
	if errors.Is(err, sql.ErrNoRows) {
		return api.SubmitResult{}, false, nil
	}
	return api.SubmitResult{Job: j, Joined: true}, err == nil, err
}

func (t *txn) remember(ctx context.Context, org string, sub store.Submission, res api.SubmitResult) error {
	if sub.Request.RequestID == "" {
		return nil
	}
	id := res.Job.ID
	if res.Group != nil {
		id = res.Group.ID
	}
	_, err := t.ExecContext(ctx, `INSERT INTO requests (org, token, request_id, job_id, joined) VALUES (?, ?, ?, ?, ?)`,
		org, sub.Actor, sub.Request.RequestID, id, res.Joined)
	return err
}

// idleMachineFits applies the scheduler's fit test, with the job's learned cost, to the waiting
// machines: their running jobs, the class counts and one estimate, nothing more.
func (t *txn) idleMachineFits(ctx context.Context, org string, spec api.JobSpec, req api.SubmitRequest) (bool, error) {
	waiting := t.s.waiting(org)
	if len(waiting) == 0 {
		return false, nil
	}
	raw, err := settings(ctx, t, org)
	if err != nil {
		return false, err
	}
	set := store.SchedSettings(raw)
	views, err := machineViews(ctx, t, org)
	if err != nil {
		return false, err
	}
	key := store.ProfileKey(req.Project, req.Scope, req.Command)
	est, err := t.s.estimates(ctx, t, org, set, []string{key})
	if err != nil {
		return false, err
	}
	cpus, mem := spec.Total()
	j := sched.Job{Need: sched.SchedCost(sched.Resources{CPUs: cpus, Mem: mem}, est[key]), Class: spec.Cost.Class, Requires: spec.Requires}
	st := &sched.State{Policy: set.Policy}
	host := hostInput{away: t.s.ownerAway(org, t.now), sick: t.s.unhealthy(org, t.now)} // the views are fresh: their jobs' current memory too
	host.disk, _ = t.s.diskShort(org, t.now, set.MinFreeDisk)
	if set.HostMemory {
		host.avail, _ = t.s.hostMem(org, t.now)
	}
	for _, name := range waiting {
		if _, short := host.disk[name]; short || host.sick[name] != "" {
			continue
		}
		if v, ok := views[name]; ok && v.quar.holds(t.now) {
			continue
		}
		if v, ok := views[name]; ok && !host.away[name] {
			m := v.sched
			for _, row := range v.running {
				m.Running = append(m.Running, row.run)
			}
			host.apply(&m)
			v.quar.apply(&m, t.now)
			st.Machines = append(st.Machines, m)
		}
	}
	for _, name := range waiting {
		if st.Eligible(name, j) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) Cancel(ctx context.Context, org, id, reason, actor string, ownerOnly bool) (api.CancelResult, error) {
	res := api.CancelResult{Cancelled: []string{}, Stopping: []string{}}
	err := s.tx(ctx, func(t *txn) error {
		j, err := getJob(ctx, t, org, id)
		if err != nil {
			return err
		}
		if ownerOnly && !api.SameSubmitter(j.SubmittedBy, actor) {
			return api.E(api.CodeForbidden, "ask a token with operate scope", "job %s was submitted by %s; a submit token may only cancel its own jobs", id, j.SubmittedBy)
		}
		return t.cancel(ctx, j, reason, actor, &res)
	})
	return res, err
}

func (s *Store) CancelMatching(ctx context.Context, org string, f api.JobFilter, reason, actor string) (api.CancelResult, error) {
	res := api.CancelResult{Cancelled: []string{}, Stopping: []string{}}
	active := []string{api.StateQueued, api.StateRunning}
	if len(f.States) > 0 {
		active = slices.DeleteFunc(slices.Clone(f.States), func(s string) bool { return !slices.Contains(active, s) })
		if len(active) == 0 {
			return res, nil
		}
	}
	f.States = active
	err := s.tx(ctx, func(t *txn) error {
		jobs, err := selectJobs(ctx, t, org, f, 0)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if err := t.cancel(ctx, j, reason, actor, &res); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func (t *txn) cancel(ctx context.Context, j api.Job, reason, actor string, res *api.CancelResult) error {
	if reason == "" {
		reason = "cancelled by " + actor
	}
	switch {
	case j.State == api.StateQueued:
		res.Cancelled = append(res.Cancelled, j.ID)
		return t.finish(ctx, j, api.StateCancelled, nil, reason, actor)
	case j.State == api.StateRunning && !j.CancelReq:
		res.Stopping = append(res.Stopping, j.ID)
		// A cancel replaces a pending preemption: one stop request per job.
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET stop = ?, stop_for = '', reason = ? WHERE id = ?`, sched.StopCancel, reason, j.ID); err != nil {
			return err
		}
		if err := t.marker(ctx, j.Org, j.ID, "cancel requested: %s", reason); err != nil {
			return err
		}
		return t.emit(ctx, jobEvent(api.EvJobCancelRequested, actor, j, map[string]any{"reason": reason}))
	case j.State == api.StateRunning:
		res.Stopping = append(res.Stopping, j.ID)
	}
	return nil
}

// finish moves a job to a final state, ends its lease and emits job.finished.
func (t *txn) finish(ctx context.Context, j api.Job, state string, exit *int, reason, actor string) error {
	var exitArg any
	if exit != nil {
		exitArg = *exit
	}
	if err := t.chargeFair(ctx, j.ID); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET state = ?, exit_code = ?, reason = ?, finished_at = ?,
		lease_id = '', lease_expires = 0, phase = '' WHERE id = ?`, state, exitArg, reason, ms(t.now), j.ID); err != nil {
		return err
	}
	msg := state
	if exit != nil {
		msg += " (exit " + itoa(*exit) + ")"
	}
	if reason != "" {
		msg += ": " + reason
	}
	if err := t.marker(ctx, j.Org, j.ID, "%s", msg); err != nil {
		return err
	}
	data := map[string]any{"state": state, "attempt": j.Attempt, "reason": reason}
	if exit != nil {
		data["exit_code"] = *exit
	}
	if err := t.emit(ctx, jobEvent(api.EvJobFinished, actor, j, data)); err != nil {
		return err
	}
	if (state == api.StatePassed || state == api.StateFailed) && j.CachedFrom == "" && j.Fingerprint != "" {
		if err := t.markFlaky(ctx, j, state); err != nil {
			return err
		}
	}
	if j.Group != "" && api.Failed(state) {
		return t.failGroup(ctx, j, actor)
	}
	return nil
}

// flakyQuery finds the latest original run with a fingerprint that ended in a state, and
// flakyMarkQuery marks every such run with it flaky, one state at a time: the fingerprint's
// partial indexes each name one state, and a state given as a parameter matches neither (see
// groupJobsQuery). The passed one names its index: without statistics SQLite may take jobs_state.
var flakyQuery = map[string]string{
	api.StatePassed: `SELECT id FROM jobs INDEXED BY jobs_fingerprint WHERE org = ? AND fingerprint = ? AND fingerprint != ''
		AND cached_from = '' AND state = 'passed' AND id != ? ORDER BY seq DESC LIMIT 1`,
	api.StateFailed: `SELECT id FROM jobs WHERE org = ? AND fingerprint = ? AND fingerprint != '' AND cached_from = ''
		AND state = 'failed' AND id != ? ORDER BY seq DESC LIMIT 1`,
}
var flakyMarkQuery = map[string]string{
	api.StatePassed: `UPDATE jobs SET flaky = 1 WHERE org = ? AND fingerprint = ? AND fingerprint != '' AND cached_from = ''
		AND state = 'passed'`,
	api.StateFailed: `UPDATE jobs SET flaky = 1 WHERE org = ? AND fingerprint = ? AND fingerprint != '' AND cached_from = ''
		AND state = 'failed'`,
}

// markFlaky marks j and every run with its fingerprint flaky when one of them ended with the
// opposite result: the same inputs both passed and failed. Cache hits of a flaky pass say so too.
func (t *txn) markFlaky(ctx context.Context, j api.Job, state string) error {
	other := api.StateFailed
	if state == api.StateFailed {
		other = api.StatePassed
	}
	var id string
	err := t.QueryRowContext(ctx, flakyQuery[other], j.Org, j.Fingerprint, j.ID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, st := range []string{api.StatePassed, api.StateFailed} {
		if _, err := t.ExecContext(ctx, flakyMarkQuery[st], j.Org, j.Fingerprint); err != nil {
			return err
		}
	}
	return t.marker(ctx, j.Org, j.ID, "flaky: job %s %s with the same inputs", id, other)
}

func (s *Store) Withdraw(ctx context.Context, org, id, actor string) (api.Job, error) {
	var out api.Job
	err := s.tx(ctx, func(t *txn) error {
		j, err := getJob(ctx, t, org, id)
		if err != nil {
			return err
		}
		if !j.Handoff {
			return api.E(api.CodeNotWithdrawable, "jobs.cancel", "job %s was not submitted as a handoff", id)
		}
		if j.State != api.StateQueued {
			return api.E(api.CodeNotQueued, "jobs.wait "+id, "job %s is %s, not queued", id, j.State)
		}
		if err := t.finish(ctx, j, api.StateWithdrawn, nil, "withdrawn by "+actor, actor); err != nil {
			return err
		}
		out, err = getJob(ctx, t, org, id)
		return err
	})
	return out, err
}

func (s *Store) Prioritize(ctx context.Context, org, id, actor string) (api.Job, error) {
	var out api.Job
	err := s.tx(ctx, func(t *txn) error {
		j, err := getJob(ctx, t, org, id)
		if err != nil {
			return err
		}
		if j.State != api.StateQueued {
			return api.E(api.CodeNotQueued, "jobs.get "+id, "job %s is %s, not queued", id, j.State)
		}
		var top int
		if err := t.QueryRowContext(ctx, `SELECT COALESCE(MAX(priority), 0) FROM jobs WHERE org = ? AND state = 'queued'`, org).Scan(&top); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET priority = ? WHERE id = ?`, top+1, id); err != nil {
			return err
		}
		if out, err = getJob(ctx, t, org, id); err != nil {
			return err
		}
		return t.emit(ctx, jobEvent(api.EvJobPrioritized, actor, out, map[string]any{"priority": out.Priority}))
	})
	return out, err
}

func short(commit string) string { return commit[:min(12, len(commit))] }
