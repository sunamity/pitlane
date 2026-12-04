package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// agentsQuery reads the jobs agents.list groups: created or finished since the cutoff, or still
// active, at most agentsMaxJobs of them, newest first. Each OR term carries org so that it has
// its own index (jobs_created, jobs_finished, jobs_state) and SQLite answers it from those, never
// scanning the org's jobs.
const agentsQuery = `SELECT id, seq, project, scope, title, state, branch, labels, submitted_by, created_at, started_at, finished_at
	FROM jobs WHERE (org = ?1 AND created_at >= ?2) OR (org = ?1 AND finished_at >= ?2) OR (org = ?1 AND state IN ('queued', 'running'))
	ORDER BY seq DESC LIMIT ?3`

// agentsMaxJobs caps the jobs agents.list reads: on a busy server the newest ones are enough to
// show the recent sessions.
const agentsMaxJobs = 2000

func (s *Store) Agents(ctx context.Context, org string, since time.Time) ([]api.AgentSession, error) {
	cut := ms(since)
	rows, err := s.db.QueryContext(ctx, agentsQuery, org, cut, agentsMaxJobs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.AgentRow
	for rows.Next() {
		var r store.AgentRow
		var labels string
		var created int64
		var started, finished sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Seq, &r.Project, &r.Scope, &r.Title, &r.State, &r.Branch, &labels, &r.SubmittedBy,
			&created, &started, &finished); err != nil {
			return nil, err
		}
		r.Labels = fromJSON[map[string]string](labels)
		r.CreatedAt, r.StartedAt, r.FinishedAt = fromMs(created), fromNullMs(started), fromNullMs(finished)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.GroupAgents(out), nil
}
