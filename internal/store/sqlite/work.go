package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Pull requests (vcs_prs) and release state (vcs_release) are what the VCS sync last read, per
// project and repository: a project whose vcs.repo changes starts afresh, and the old rows age
// out (PurgeWork).

func (s *Store) PutWork(ctx context.Context, org, project, repo string, u store.WorkUpdate) error {
	return s.tx(ctx, func(t *txn) error {
		now := ms(t.now)
		// A project with issues links them to the pull requests that mention them, and closes
		// them on a merge: from the stored state, this sync is the one that saw it merge.
		key, claimed, err := t.issueKey(ctx, org, project)
		if err != nil {
			return err
		}
		var before map[int]storedPR
		if key != "" && len(u.PRs) > 0 {
			if before, err = prStates(ctx, t, org, project, repo); err != nil {
				return err
			}
		}
		changed := 0
		numbers := make([]any, 0, len(u.PRs))
		for _, pr := range u.PRs {
			var closed any
			if pr.ClosedAt != nil {
				closed = ms(*pr.ClosedAt)
			}
			// Only a changed body is written: an unchanged pull request is no change.
			res, err := t.ExecContext(ctx, `INSERT INTO vcs_prs (org, project, repo, number, state, closed_at, body, synced_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (org, project, repo, number) DO UPDATE SET
				state = excluded.state, closed_at = excluded.closed_at, body = excluded.body, synced_at = excluded.synced_at
				WHERE vcs_prs.body IS NOT excluded.body`,
				org, project, repo, pr.Number, pr.State, closed, toJSON(pr), now)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed++
			}
			numbers = append(numbers, pr.Number)
		}
		// The rest were seen unchanged: they are still synced (PurgeWork's staleness).
		if len(numbers) > 0 {
			if _, err := t.ExecContext(ctx, `UPDATE vcs_prs SET synced_at = ? WHERE org = ? AND project = ? AND repo = ? AND synced_at < ? AND number IN (`+placeholders(len(numbers))+`)`,
				append([]any{now, org, project, repo, now}, numbers...)...); err != nil {
				return err
			}
		}
		release := false
		if u.Release != nil {
			res, err := t.ExecContext(ctx, `INSERT INTO vcs_release (org, project, repo, body, synced_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (org, project) DO UPDATE SET repo = excluded.repo, body = excluded.body, synced_at = excluded.synced_at
				WHERE vcs_release.body IS NOT excluded.body OR vcs_release.repo IS NOT excluded.repo`,
				org, project, repo, toJSON(u.Release), now)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			release = n > 0
			if !release {
				if _, err := t.ExecContext(ctx, `UPDATE vcs_release SET synced_at = ? WHERE org = ? AND project = ?`, now, org, project); err != nil {
					return err
				}
			}
		}
		if err := t.syncApprovals(ctx, org, project, u); err != nil {
			return err
		}
		if key != "" {
			if err := t.syncIssues(ctx, org, project, key, claimed, u, before); err != nil {
				return err
			}
		}
		if changed == 0 && !release {
			return nil
		}
		return t.record(ctx, api.Event{Org: org, Type: api.EvWorkUpdated, Project: project,
			Data: map[string]any{"repo": repo, "prs": changed, "release": release}})
	})
}

// storedPR is what the store has of a pull request, for syncIssues.
type storedPR struct {
	state, title, headRef string
	updatedAt             time.Time
}

// prStates reads what the store has of each of a project's pull requests in repo.
func prStates(ctx context.Context, q querier, org, project, repo string) (map[int]storedPR, error) {
	rows, err := q.QueryContext(ctx, `SELECT number, state, body FROM vcs_prs WHERE org = ? AND project = ? AND repo = ?`, org, project, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]storedPR{}
	for rows.Next() {
		var n int
		var state, body string
		if err := rows.Scan(&n, &state, &body); err != nil {
			return nil, err
		}
		pr := fromJSON[api.PullRequest](body)
		out[n] = storedPR{state: state, title: pr.Title, headRef: pr.HeadRef, updatedAt: pr.UpdatedAt}
	}
	return out, rows.Err()
}

func (s *Store) PullRequests(ctx context.Context, org, project, repo string) ([]api.PullRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT body FROM vcs_prs WHERE org = ? AND project = ? AND repo = ? ORDER BY number DESC`, org, project, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.PullRequest{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, fromJSON[api.PullRequest](body))
	}
	return out, rows.Err()
}

func (s *Store) ReleaseState(ctx context.Context, org, project, repo string) (api.ReleaseState, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `SELECT body FROM vcs_release WHERE org = ? AND project = ? AND repo = ?`, org, project, repo).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return api.ReleaseState{}, nil
	}
	return fromJSON[api.ReleaseState](body), err
}

// workCols are the columns of a job the Work view uses. The jobs_work index holds every one of
// them: most sit after outputs in the row, where reading one walks the whole outputs, for
// thousands of jobs gigabytes, on the server's only database connection.
const workCols = `seq, id, project, scope, commit_sha, state, machine, submitted_by, labels, title, branch, repo, group_id, shard, shards,
	created_at, started_at, finished_at`

// workJobsQuery reads a project's jobs for the Work view: created or finished since the cutoff,
// or active, newest first, from the jobs_work index alone. seq > 0 (always true) admits the partial
// index: no other query states it, so SQLite never takes this wide index for one of those.
const workJobsQuery = `SELECT ` + workCols + ` FROM jobs INDEXED BY jobs_work
	WHERE seq > 0 AND org = ?1 AND project = ?3 AND (created_at >= ?2 OR finished_at >= ?2 OR state IN ('queued', 'running'))
	ORDER BY seq DESC LIMIT ?4`

// workHeadJobsQuery reads the jobs on given commits (the open pull requests' heads, a JSON
// array ?4) that workJobsQuery does not: ended before its cutoff ?3. A pull request untouched
// for weeks still shows its passing jobs.
const workHeadJobsQuery = `SELECT ` + workCols + ` FROM jobs INDEXED BY jobs_work
	WHERE seq > 0 AND org = ?1 AND project = ?2 AND commit_sha IN (SELECT value FROM json_each(?4))
	AND created_at < ?3 AND finished_at < ?3
	ORDER BY seq DESC LIMIT ?5`

// workMaxJobs caps the jobs the Work view joins, per query.
const workMaxJobs = 2000

func (s *Store) Work(ctx context.Context, org string, p api.Project) ([]api.WorkStage, error) {
	var prs []api.PullRequest
	if p.Spec.VCS != nil {
		var err error
		if prs, err = s.PullRequests(ctx, org, p.Name, p.Spec.VCS.Repo); err != nil {
			return nil, err
		}
	}
	now := s.now()
	cutoff := ms(now.Add(-store.WorkWindow))
	jobs, err := s.workJobs(ctx, workJobsQuery, org, cutoff, p.Name, workMaxJobs)
	if err != nil {
		return nil, err
	}
	var heads []string
	for _, pr := range prs {
		if pr.State == api.PROpen || pr.State == api.PRDraft {
			heads = append(heads, pr.HeadSHA)
		}
	}
	if len(heads) > 0 {
		old, err := s.workJobs(ctx, workHeadJobsQuery, org, p.Name, cutoff, toJSON(heads), workMaxJobs)
		if err != nil {
			return nil, err
		}
		// Disjoint from jobs, and all older: newest first still.
		jobs = append(jobs, old...)
	}
	if err := s.annotateActive(ctx, org, jobs); err != nil {
		return nil, err
	}
	return store.BuildWork(p.Spec.VCS, prs, jobs, now), nil
}

// annotateActive replaces the active ones of jobs (workCols) by their whole records with the
// scheduler's view of them, which needs their spec. There are few, and they have no outputs yet.
func (s *Store) annotateActive(ctx context.Context, org string, jobs []api.Job) error {
	at := map[int64]int{}
	seqs := []int64{}
	for i, j := range jobs {
		if !api.Final(j.State) {
			at[j.Seq] = i
			seqs = append(seqs, j.Seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE org = ? AND seq IN (SELECT value FROM json_each(?)) ORDER BY seq DESC`, org, toJSON(seqs))
	if err != nil {
		return err
	}
	defer rows.Close()
	var active []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return err
		}
		active = append(active, j)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close() // Annotate needs the connection.
	if err := s.Annotate(ctx, org, active); err != nil {
		return err
	}
	for _, j := range active {
		jobs[at[j.Seq]] = j
	}
	return nil
}

// workJobs runs one of the Work view's job queries.
func (s *Store) workJobs(ctx context.Context, query string, args ...any) ([]api.Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []api.Job
	for rows.Next() {
		var j api.Job
		var labels string
		var created int64
		var started, finished sql.NullInt64
		if err := rows.Scan(&j.Seq, &j.ID, &j.Project, &j.Scope, &j.Commit, &j.State, &j.Machine, &j.SubmittedBy, &labels, &j.Title,
			&j.Branch, &j.Repo, &j.Group, &j.Shard, &j.Shards, &created, &started, &finished); err != nil {
			return nil, err
		}
		j.Org, j.Labels = args[0].(string), fromJSON[map[string]string](labels)
		j.CreatedAt, j.StartedAt, j.FinishedAt = fromMs(created), fromNullMs(started), fromNullMs(finished)
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) PurgeWork(ctx context.Context, org string, closedBefore, staleBefore time.Time) (int, error) {
	n := 0
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `DELETE FROM vcs_prs WHERE org = ? AND (closed_at < ? OR synced_at < ?)`, org, ms(closedBefore), ms(staleBefore))
		if err != nil {
			return err
		}
		k, _ := res.RowsAffected()
		n = int(k)
		_, err = t.ExecContext(ctx, `DELETE FROM vcs_release WHERE org = ? AND synced_at < ?`, org, ms(staleBefore))
		return err
	})
	return n, err
}
