package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

const groupCols = `id, org, project, scope, commit_sha, project_ver, labels, priority, submitted_by, created_at, shards,
	title, description, branch, repo`

func groupNotFound(id string) error { return notFound("group", id, "groups.list") }

// getGroup reads a group with the latest job of each shard; its state is derived from them.
func getGroup(ctx context.Context, q querier, org, id string) (api.Group, error) {
	var g api.Group
	var labels string
	var created int64
	err := q.QueryRowContext(ctx, `SELECT `+groupCols+` FROM job_groups WHERE org = ? AND id = ?`, org, id).Scan(&g.ID, &g.Org,
		&g.Project, &g.Scope, &g.Commit, &g.ProjectVer, &labels, &g.Priority, &g.SubmittedBy, &created, &g.Shards,
		&g.Title, &g.Description, &g.Branch, &g.Repo)
	if errors.Is(err, sql.ErrNoRows) {
		return g, groupNotFound(id)
	}
	if err != nil {
		return g, err
	}
	g.Labels, g.CreatedAt = fromJSON[map[string]string](labels), fromMs(created)
	if g.Labels == nil {
		g.Labels = map[string]string{}
	}
	jobs, err := groupJobs(ctx, q, org, id)
	if err != nil {
		return g, err
	}
	fillGroup(&g, api.LatestShards(jobs))
	return g, nil
}

// groupJobsQuery reads a group's jobs. Keys such as group_id, dedupe_key, supersede_key and
// fingerprint have partial indexes that leave out the empty key, and SQLite uses one only when
// the query itself rules the empty key out: a parameter does not. Without them it reads every
// job of the org from the table, and these columns sit after the large outputs column.
const groupJobsQuery = `SELECT ` + jobCols + ` FROM jobs WHERE org = ? AND group_id = ? AND group_id != '' ORDER BY seq`

// groupJobs reads every job of a group, retried shards' earlier jobs included.
func groupJobs(ctx context.Context, q querier, org, id string) ([]api.Job, error) {
	rows, err := q.QueryContext(ctx, groupJobsQuery, org, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// fillGroup sets what a group derives from the latest job of each shard.
func fillGroup(g *api.Group, latest []api.Job) {
	g.Jobs, g.Counts = latest, api.GroupCounts(latest)
	for _, j := range latest {
		if j.CachedFrom != "" {
			g.Cached++
		}
	}
	g.State = api.GroupState(latest, g.Shards)
	done := len(latest) == g.Shards
	for _, j := range latest {
		if j.StartedAt != nil && (g.StartedAt == nil || j.StartedAt.Before(*g.StartedAt)) {
			g.StartedAt = j.StartedAt
		}
		if !api.Final(j.State) {
			done = false
		}
	}
	if done {
		for _, j := range latest {
			if j.FinishedAt != nil && (g.FinishedAt == nil || j.FinishedAt.After(*g.FinishedAt)) {
				g.FinishedAt = j.FinishedAt
			}
		}
	}
}

func (s *Store) Group(ctx context.Context, org, id string) (api.Group, error) {
	return getGroup(ctx, s.db, org, id)
}

func (s *Store) GroupState(ctx context.Context, org, id string) (string, error) {
	g, err := getGroup(ctx, s.db, org, id)
	return g.State, err
}

func (s *Store) Groups(ctx context.Context, org string, f api.JobFilter) ([]api.Group, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	query := `SELECT id, labels FROM job_groups WHERE org = ?`
	args := []any{org}
	if f.Project != "" {
		query += ` AND project = ?`
		args = append(args, f.Project)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY seq DESC`, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id, labels string
		if err := rows.Scan(&id, &labels); err != nil {
			rows.Close()
			return nil, err
		}
		if labelsMatch(fromJSON[map[string]string](labels), f.Labels) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []api.Group{}
	for _, id := range ids {
		if len(out) >= limit {
			break
		}
		g, err := getGroup(ctx, s.db, org, id)
		if err != nil {
			return nil, err
		}
		if len(f.States) == 0 || slices.Contains(f.States, g.State) {
			out = append(out, g)
		}
	}
	return out, nil
}

// activeGroupQuery finds the groups with a dedupe key that have a shard queued or running, by
// index on both tables (see groupJobsQuery).
const activeGroupQuery = `SELECT id FROM job_groups g WHERE org = ? AND dedupe_key = ? AND dedupe_key != ''
	AND EXISTS (SELECT 1 FROM jobs j WHERE j.org = g.org AND j.group_id = g.id AND j.group_id != ''
		AND j.state IN ('queued', 'running'))
	ORDER BY seq`

// shareGroupQuery marks a group's jobs as shared by another submitter.
const shareGroupQuery = `UPDATE jobs SET shared = 1 WHERE org = ? AND group_id = ? AND group_id != ''`

// groupQueuedQuery reads a group's queued shards but one.
const groupQueuedQuery = `SELECT ` + jobCols + ` FROM jobs WHERE org = ? AND group_id = ? AND group_id != ''
	AND state = 'queued' AND id != ?`

// findActiveGroup returns the group with the dedupe key that is still going: a shard is queued
// or running, none is being cancelled and none of the latest has failed.
func (t *txn) findActiveGroup(ctx context.Context, org, key string) (api.Group, bool, error) {
	if key == "" {
		return api.Group{}, false, nil
	}
	rows, err := t.QueryContext(ctx, activeGroupQuery, org, key)
	if err != nil {
		return api.Group{}, false, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return api.Group{}, false, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return api.Group{}, false, err
	}
	for _, id := range ids {
		g, err := getGroup(ctx, t, org, id)
		if err != nil {
			return g, false, err
		}
		doomed := false
		for _, j := range g.Jobs {
			doomed = doomed || j.CancelReq || api.Failed(j.State)
		}
		if !doomed {
			return g, true, nil
		}
	}
	return api.Group{}, false, nil
}

// submitGroup queues a sharded run: the group and its n shard jobs, each scheduled on its own.
func (t *txn) submitGroup(ctx context.Context, org string, sub store.Submission, p api.Project, spec api.JobSpec, key string, text store.JobText, n int) (api.SubmitResult, error) {
	req := sub.Request
	if req.Handoff || req.IfIdle {
		return api.SubmitResult{}, api.E(api.CodeBadRequest, "submit without handoff or if_idle, or with shards 1",
			"a sharded run cannot be a handoff: its shards are scheduled one by one")
	}
	gkey := store.GroupDedupeKey(key, n)
	supersede := store.SupersedeKey(sub.Actor, req)
	if g, found, err := t.findActiveGroup(ctx, org, gkey); err != nil || found {
		res := api.SubmitResult{Group: &g, Joined: true}
		if err == nil && otherSubmitter(g.SubmittedBy, g.Labels, sub) {
			_, err = t.ExecContext(ctx, shareGroupQuery, org, g.ID)
		}
		if err == nil {
			res.Superseded, err = t.supersede(ctx, org, sub.Actor, supersede, "", g.ID)
		}
		if err == nil {
			err = t.remember(ctx, org, sub, res)
		}
		return res, err
	}
	labels := req.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	sc := p.Spec.Scopes[req.Scope]
	gid := newID("g")
	if _, err := t.ExecContext(ctx, `INSERT INTO job_groups (id, org, project, scope, commit_sha, project_ver, labels, priority,
		dedupe_key, submitted_by, created_at, shards, title, description, branch, repo) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		gid, org, req.Project, req.Scope, req.Commit, p.Version, toJSON(labels), req.Priority, gkey, sub.Actor, ms(t.now), n,
		text.Title, text.Description, text.Branch, text.Repo); err != nil {
		return api.SubmitResult{}, err
	}
	profile := store.ShardProfileKey(store.ProfileKey(req.Project, req.Scope, req.Command), n)
	ttl, err := t.cacheTTL(ctx, org, req.NoCache)
	if err != nil {
		return api.SubmitResult{}, err
	}
	queued := false
	for shard := 1; shard <= n; shard++ {
		sp := spec
		store.ApplyShard(&sp, sc, shard, n)
		row := newJob{profile: profile, group: gid, shard: shard, shards: n, fingerprint: store.Fingerprint(p, req.Scope, sub.Tree, sp, shard, n),
			supersede: supersede}
		src, err := t.cacheSource(ctx, org, row.fingerprint, ttl)
		if err != nil {
			return api.SubmitResult{}, err
		}
		queued = queued || src.ID == ""
		if _, err := t.addJob(ctx, org, sub, p, sp, text, row, src); err != nil {
			return api.SubmitResult{}, err
		}
	}
	if queued {
		if err := t.wantImages(ctx, org, spec); err != nil {
			return api.SubmitResult{}, err
		}
	}
	g, err := getGroup(ctx, t, org, gid)
	if err != nil {
		return api.SubmitResult{}, err
	}
	res := api.SubmitResult{Group: &g}
	if res.Superseded, err = t.supersede(ctx, org, sub.Actor, supersede, "", gid); err != nil {
		return res, err
	}
	return res, t.remember(ctx, org, sub, res)
}

// queued logs and announces a job just inserted.
func (t *txn) queued(ctx context.Context, org, id, actor string) error {
	j, err := getJob(ctx, t, org, id)
	if err != nil {
		return err
	}
	if err := t.marker(ctx, org, id, "queued %s/%s%s at %s (project v%d) by %s", j.Project, j.Scope, shardNote(j), short(j.Commit), j.ProjectVer, actor); err != nil {
		return err
	}
	return t.emitQueued(ctx, j, actor)
}

func (t *txn) emitQueued(ctx context.Context, j api.Job, actor string) error {
	return t.emit(ctx, jobEvent(api.EvJobQueued, actor, j, map[string]any{"state": j.State, "scope": j.Scope, "commit": j.Commit}))
}

func shardNote(j api.Job) string {
	if j.Shards == 0 {
		return ""
	}
	return " shard " + j.ShardLabel()
}

// failGroup cancels the queued shards of a group a shard of which just failed: the run has failed
// already. Running shards finish, so the group reports every failure it can.
func (t *txn) failGroup(ctx context.Context, failed api.Job, actor string) error {
	rows, err := t.QueryContext(ctx, groupQueuedQuery, failed.Org, failed.Group, failed.ID)
	if err != nil {
		return err
	}
	var queued []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return err
		}
		queued = append(queued, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, j := range queued {
		if err := t.finish(ctx, j, api.StateCancelled, nil, fmt.Sprintf("shard %s failed", failed.ShardLabel()), actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CancelGroup(ctx context.Context, org, id, reason, actor string, ownerOnly bool) (api.CancelResult, error) {
	res := api.CancelResult{Cancelled: []string{}, Stopping: []string{}}
	err := s.tx(ctx, func(t *txn) error {
		g, err := getGroup(ctx, t, org, id)
		if err != nil {
			return err
		}
		if ownerOnly && !api.SameSubmitter(g.SubmittedBy, actor) {
			return api.E(api.CodeForbidden, "ask a token with operate scope", "group %s was submitted by %s; a submit token may only cancel its own groups", id, g.SubmittedBy)
		}
		for _, j := range g.Jobs {
			if err := t.cancel(ctx, j, reason, actor, &res); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func (s *Store) RetryGroup(ctx context.Context, org, id string, shard int, actor string) (api.Group, error) {
	var out api.Group
	err := s.tx(ctx, func(t *txn) error {
		g, err := getGroup(ctx, t, org, id)
		if err != nil {
			return err
		}
		if shard < 0 || shard > g.Shards {
			return api.E(api.CodeBadRequest, "groups.get "+id, "group %s has shards 1 to %d, not %d", id, g.Shards, shard)
		}
		var redo []api.Job
		for _, j := range g.Jobs {
			if shard != 0 && j.Shard != shard {
				continue
			}
			if !api.Final(j.State) {
				if shard != 0 {
					return api.E(api.CodeConflict, "groups.wait "+id, "shard %s of %s is %s", j.ShardLabel(), id, j.State)
				}
				continue
			}
			if shard != 0 || j.State != api.StatePassed {
				redo = append(redo, j)
			}
		}
		if len(redo) == 0 {
			return api.E(api.CodeConflict, "groups.get "+id, "group %s has no finished shard that did not pass", id)
		}
		for _, old := range redo {
			if _, err := t.requeueCopy(ctx, org, old, actor); err != nil {
				return err
			}
		}
		out, err = getGroup(ctx, t, org, id)
		return err
	})
	return out, err
}

// RetryJob queues a copy of a finished job that is in no group (a shard is retried through
// RetryGroup), linked to it by retry_of. A job the server pinned to a machine is not retried: it
// is the server's own, and its machine may be gone. The copy only reads the snapshot cache.
func (s *Store) RetryJob(ctx context.Context, org, id, actor string) (api.Job, error) {
	var out api.Job
	err := s.tx(ctx, func(t *txn) error {
		old, err := getJob(ctx, t, org, id)
		if err != nil {
			return err
		}
		switch {
		case old.Group != "":
			return api.E(api.CodeConflict, "groups.retry "+old.Group, "job %s is shard %d of group %s: retry the shard", id, old.Shard, old.Group)
		case !api.Final(old.State):
			return api.E(api.CodeConflict, "jobs.wait "+id, "job %s is %s, not finished", id, old.State)
		case old.Pin != "":
			return api.E(api.CodeConflict, "", "job %s is pinned to machine %s by the server and is not retried", id, old.Pin)
		}
		nid, err := t.requeueCopy(ctx, org, old, actor)
		if err != nil {
			return err
		}
		// The snapshot write grant was decided for the first submission, under the project's
		// config then: a retry only reads the cache.
		if sn := old.Spec.Snapshots; sn != nil && sn.Write {
			spec, copied := old.Spec, *sn
			copied.Write, copied.Why = false, "read only: a retry"
			spec.Snapshots = &copied
			if _, err := t.ExecContext(ctx, `UPDATE jobs SET spec = ? WHERE id = ?`, toJSON(spec), nid); err != nil {
				return err
			}
		}
		out, err = getJob(ctx, t, org, nid)
		return err
	})
	return out, err
}

// requeueCopy queues a new job with what old was submitted with (its group and shard too),
// owned by actor and linked to old by retry_of, and returns its id. No dedupe key: a retry is
// asked for on purpose.
func (t *txn) requeueCopy(ctx context.Context, org string, old api.Job, actor string) (string, error) {
	nid := newID("j")
	if _, err := t.ExecContext(ctx, `INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority,
		dedupe_key, handoff, state, submitted_by, created_at, class, cpus, mem, requires, queued_at, profile_key, fair_key, preemptible,
		title, description, branch, repo, group_id, shard, shards, fingerprint, retry_of)
		SELECT ?, org, project, scope, commit_sha, project_ver, spec, labels, priority, '', 0, 'queued', ?, ?, class, cpus, mem,
		requires, ?, profile_key, fair_key, preemptible, title, description, branch, repo, group_id, shard, shards, fingerprint, id
		FROM jobs WHERE org = ? AND id = ?`, nid, actor, ms(t.now), ms(t.now), org, old.ID); err != nil {
		return "", err
	}
	if err := t.wantImages(ctx, org, old.Spec); err != nil {
		return "", err
	}
	return nid, t.queued(ctx, org, nid, actor)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
