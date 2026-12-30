package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

type newJob struct {
	key         string
	handoff     bool
	profile     string
	group       string
	shard       int
	shards      int
	fingerprint string
	supersede   string // store.SupersedeKey
}

func (t *txn) addJob(ctx context.Context, org string, sub store.Submission, p api.Project, spec api.JobSpec, text store.JobText, row newJob, src api.Job) (string, error) {
	req := sub.Request
	labels := req.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	cpus, mem := spec.Total()
	id := newID("j")
	_, err := t.ExecContext(ctx, `INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority,
		dedupe_key, handoff, state, submitted_by, created_at, class, cpus, mem, requires, queued_at, profile_key, fair_key, preemptible,
		title, description, branch, repo, group_id, shard, shards, fingerprint, cached_from, supersede_key, pin)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, org, req.Project, req.Scope, req.Commit, p.Version, toJSON(spec), toJSON(labels), req.Priority,
		row.key, row.handoff, api.StateQueued, sub.Actor, ms(t.now), spec.Cost.Class, cpus, mem, toJSON(spec.Requires),
		ms(t.now), row.profile, store.FairKey(labels, sub.Actor), spec.Preemptible,
		text.Title, text.Description, text.Branch, text.Repo, row.group, row.shard, row.shards, row.fingerprint, src.ID, row.supersede, sub.Pin)
	if err != nil {
		return id, err
	}
	if src.ID == "" {
		return id, t.queued(ctx, org, id, sub.Actor)
	}
	return id, t.cacheHit(ctx, org, id, src, sub.Actor)
}

func (t *txn) cacheTTL(ctx context.Context, org string, bypass bool) (time.Duration, error) {
	if bypass {
		return 0, nil
	}
	st, err := settings(ctx, t, org)
	return store.CacheTTL(st), err
}

// cacheSourceQuery reads the latest passed original run with a fingerprint, by its index (see
// groupJobsQuery), unless its outputs were purged: a hit shows its source's.
const cacheSourceQuery = `SELECT ` + jobCols + ` FROM jobs WHERE org = ? AND fingerprint = ? AND fingerprint != ''
	AND state = 'passed' AND cached_from = '' AND exit_code = 0 AND finished_at >= ?
	AND NOT EXISTS (SELECT 1 FROM job_outputs o WHERE o.job = jobs.id AND octet_length(o.files) = 0) ORDER BY finished_at DESC, seq DESC LIMIT 1`

func (t *txn) cacheSource(ctx context.Context, org, fingerprint string, ttl time.Duration) (api.Job, error) {
	if fingerprint == "" || ttl <= 0 {
		return api.Job{}, nil
	}
	j, err := scanJob(t.QueryRowContext(ctx, cacheSourceQuery, org, fingerprint, ms(t.now.Add(-ttl))))
	if errors.Is(err, sql.ErrNoRows) {
		return api.Job{}, nil
	}
	return j, err
}

func (t *txn) cacheHit(ctx context.Context, org, id string, src api.Job, actor string) error {
	if err := t.copyOutputs(ctx, id, src.ID); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET flaky = (SELECT flaky FROM jobs WHERE id = ?1) WHERE id = ?2`, src.ID, id); err != nil {
		return err
	}
	j, err := getJob(ctx, t, org, id)
	if err != nil {
		return err
	}
	when := ""
	if src.FinishedAt != nil {
		when = " at " + src.FinishedAt.Format("2006-01-02 15:04:05Z07:00")
	}
	if err := t.marker(ctx, org, id, "cached from job %s: %s/%s%s passed%s on %s at %s with the same inputs; its log follows",
		src.ID, j.Project, j.Scope, shardNote(j), when, src.Machine, short(src.Commit)); err != nil {
		return err
	}
	if err := t.copyLog(ctx, org, id, src.ID); err != nil {
		return err
	}
	if err := t.emitQueued(ctx, j, actor); err != nil {
		return err
	}
	exit := 0
	return t.finish(ctx, j, api.StatePassed, &exit, "cached from job "+src.ID+": it passed with the same inputs, so this job was not run again", actor)
}
