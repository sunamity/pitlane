package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// DBPrefix starts the name of every database a run creates: job_<run id>.
const DBPrefix = "job_"

// createDB copies the spec's template into the run's database.
func (r *Runner) createDB(ctx context.Context, spec api.ScreensSpec, runID string) (string, error) {
	if r.cfg.Postgres == "" {
		return "", errors.New("db mode: this machine has no screens_postgres")
	}
	name := screens.DBName(DBPrefix, runID)
	if !screens.ValidIdent(name) || !screens.ValidIdent(spec.DBTemplate) {
		return "", fmt.Errorf("db mode: %q or db_template %q is not a plain identifier", name, spec.DBTemplate)
	}
	if _, err := r.psql(ctx, fmt.Sprintf(`CREATE DATABASE %q TEMPLATE %q`, name, spec.DBTemplate)); err != nil {
		return "", fmt.Errorf("db mode: creating %s from %s: %w", name, spec.DBTemplate, err)
	}
	return name, nil
}

func (r *Runner) dropDB(ctx context.Context, name string) {
	if !screens.ValidIdent(name) || !strings.HasPrefix(name, DBPrefix) {
		return
	}
	if _, err := r.psql(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name)); err != nil {
		r.cfg.Logf("screens: dropping database %s: %v", name, err)
	}
}

// DropLeftovers drops the run databases a stopped runner left (names job_scr_...).
func (r *Runner) DropLeftovers(ctx context.Context) {
	if r.cfg.Postgres == "" {
		return
	}
	out, err := r.psql(ctx, `SELECT datname FROM pg_database WHERE datname LIKE 'job\_scr\_%'`)
	if err != nil {
		r.cfg.Logf("screens: listing leftover run databases: %v", err)
		return
	}
	for _, name := range strings.Fields(out) {
		r.dropDB(ctx, name)
	}
}

func (r *Runner) psql(ctx context.Context, sql string) (string, error) {
	cmd := exec.CommandContext(ctx, "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-d", r.cfg.Postgres, "-c", sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(tailOf(out, 5)))
	}
	return string(out), nil
}
