package server

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// A server started on the database of a release that kept outputs in the job's row moves them
// all, and they can still be downloaded.
func TestMoveOutputsAtStart(t *testing.T) {
	ctx := context.Background()
	opts := Options{DataDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s, err := New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(opts.DataDir, "pitlane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const jobs = 3
	for i := range jobs {
		if _, err := db.Exec(`INSERT INTO jobs (seq, id, org, project, scope, commit_sha, project_ver, spec, labels, priority, dedupe_key,
			handoff, state, submitted_by, created_at, finished_at, class, cpus, mem, requires, outputs)
			VALUES (?, ?, 'default', 'p', 's', 'c', 1, '{}', '{}', 0, '', 0, 'passed', 'alice', 1, 2, '', 1, 1, '[]', '{"a.txt":"aGk="}')`,
			1+i*1000, fmt.Sprintf("j%d", i)); err != nil { // far apart: more than one call's span
			t.Fatal(err)
		}
	}
	if s, err = New(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.moveOutputs(ctx)
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE outputs != '{}'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d jobs have outputs in their row, %v", left, err)
	}
	for i := range jobs {
		out, err := s.store.Outputs(ctx, api.DefaultOrg, fmt.Sprintf("j%d", i))
		if err != nil || string(out["a.txt"]) != "hi" {
			t.Fatalf("outputs: %v, %v", out, err)
		}
	}
}
