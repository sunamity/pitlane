package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

const projectCols = `org, name, version, spec, applied_by, applied_at`

func scanProject(sc interface{ Scan(...any) error }) (api.Project, error) {
	var p api.Project
	var spec string
	var at int64
	if err := sc.Scan(&p.Org, &p.Name, &p.Version, &spec, &p.AppliedBy, &at); err != nil {
		return p, err
	}
	p.Spec, p.AppliedAt = fromJSON[api.ProjectSpec](spec), fromMs(at)
	return p, nil
}

// currentProject returns the latest version, or ok=false if the project does not exist.
func currentProject(ctx context.Context, q querier, org, name string) (api.Project, bool, error) {
	p, err := scanProject(q.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects
		WHERE org = ? AND name = ? ORDER BY version DESC LIMIT 1`, org, name))
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

func unknownProject(name string) error {
	return api.E(api.CodeUnknownProject, "projects.list or projects.apply", "project %q does not exist", name)
}

func (s *Store) Project(ctx context.Context, org, name string) (api.Project, error) {
	p, ok, err := currentProject(ctx, s.db, org, name)
	if err == nil && !ok {
		err = unknownProject(name)
	}
	return p, err
}

func (s *Store) Projects(ctx context.Context, org string) ([]api.Project, error) {
	return s.projects(ctx, `SELECT `+projectCols+` FROM projects p WHERE org = ?
		AND version = (SELECT MAX(version) FROM projects WHERE org = p.org AND name = p.name) ORDER BY name`, org)
}

func (s *Store) ProjectHistory(ctx context.Context, org, name string) ([]api.Project, error) {
	out, err := s.projects(ctx, `SELECT `+projectCols+` FROM projects WHERE org = ? AND name = ? ORDER BY version DESC`, org, name)
	if err == nil && len(out) == 0 {
		err = unknownProject(name)
	}
	return out, err
}

func (s *Store) projects(ctx context.Context, q string, args ...any) ([]api.Project, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) ApplyProject(ctx context.Context, org string, spec api.ProjectSpec, dryRun bool, actor string) (api.ApplyResult, error) {
	var res api.ApplyResult
	err := s.tx(ctx, func(t *txn) error {
		var err error
		res, err = t.apply(ctx, org, spec, dryRun, actor, nil)
		return err
	})
	return res, err
}

func (s *Store) RollbackProject(ctx context.Context, org, name string, version int, actor string) (api.ApplyResult, error) {
	var res api.ApplyResult
	err := s.tx(ctx, func(t *txn) error {
		old, err := scanProject(t.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects
			WHERE org = ? AND name = ? AND version = ?`, org, name, version))
		if errors.Is(err, sql.ErrNoRows) {
			return api.E(api.CodeNotFound, "projects.history "+name, "project %s has no version %d", name, version)
		}
		if err != nil {
			return err
		}
		res, err = t.apply(ctx, org, old.Spec, false, actor, map[string]any{"rollback_of": version})
		return err
	})
	return res, err
}

func (t *txn) apply(ctx context.Context, org string, spec api.ProjectSpec, dryRun bool, actor string, extra map[string]any) (api.ApplyResult, error) {
	if err := store.ValidateSpec(spec); err != nil {
		return api.ApplyResult{}, err
	}
	if err := t.checkIssueKey(ctx, org, spec); err != nil {
		return api.ApplyResult{}, err
	}
	cur, exists, err := currentProject(ctx, t, org, spec.Project)
	if err != nil {
		return api.ApplyResult{}, err
	}
	next := store.RenderYAML(spec)
	fromName, prev := "/dev/null", ""
	if exists {
		prev = store.RenderYAML(cur.Spec)
		fromName = fmt.Sprintf("%s@v%d", cur.Name, cur.Version)
		if prev == next {
			return api.ApplyResult{Project: cur, Changed: false, Diff: "", DryRun: dryRun}, nil
		}
	}
	p := api.Project{Org: org, Name: spec.Project, Version: cur.Version + 1, Spec: spec, AppliedBy: actor, AppliedAt: fromMs(ms(t.now))}
	res := api.ApplyResult{Project: p, Changed: true, DryRun: dryRun,
		Diff: store.UnifiedDiff(fromName, fmt.Sprintf("%s@v%d", p.Name, p.Version), prev, next)}
	if dryRun {
		return res, nil
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO projects (`+projectCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
		org, p.Name, p.Version, toJSON(spec), actor, ms(t.now)); err != nil {
		return res, err
	}
	data := map[string]any{"version": p.Version}
	for k, v := range extra {
		data[k] = v
	}
	return res, t.emit(ctx, api.Event{Org: org, Type: api.EvProjectApplied, Actor: actor, Project: p.Name, Data: data})
}

func settings(ctx context.Context, q querier, org string) (api.Settings, error) {
	var body string
	err := q.QueryRowContext(ctx, `SELECT body FROM settings WHERE org = ?`, org).Scan(&body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return api.Settings{}, err
	}
	s, _ := store.NormalizeSettings(fromJSON[api.Settings](body))
	return s, nil
}

func (s *Store) Settings(ctx context.Context, org string) (api.Settings, error) {
	return settings(ctx, s.db, org)
}

func (s *Store) PutSettings(ctx context.Context, org string, in api.Settings, actor string) (api.Settings, error) {
	in, err := store.NormalizeSettings(in)
	if err != nil {
		return in, err
	}
	return in, s.tx(ctx, func(t *txn) error {
		t.learned = true // profile_window and memory_headroom shape the estimates
		if _, err := t.ExecContext(ctx, `INSERT INTO settings (org, body) VALUES (?, ?)
			ON CONFLICT (org) DO UPDATE SET body = excluded.body`, org, toJSON(in)); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvSettingsChanged, Actor: actor,
			Data: fromJSON[map[string]any](toJSON(in))}) // every setting, scheduling knobs included
	})
}
