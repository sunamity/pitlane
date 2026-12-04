package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T, now func() time.Time) store.Store {
		dir := t.TempDir()
		s, err := Open(context.Background(), Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs"), Now: now})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateToken(ctx, "default", "admin", []string{"admin"}, "h", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Authenticate(ctx, "default", "h"); err != nil {
		t.Fatal(err)
	}
}

// A database from before a column was added gets it when opened.
func TestOpenMigratesOldDatabase(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DROP INDEX jobs_profile`); err != nil {
		t.Fatal(err)
	}
	for _, c := range addedColumns {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+c.table+` DROP COLUMN `+c.column); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range addedColumns {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s.%s not added: %d %v", c.table, c.column, n, err)
		}
	}
	if _, err := s.Machines(ctx, "default"); err != nil {
		t.Fatal(err)
	}
}

// Bytes a rolled-back transaction left at the end of a log file are overwritten, not kept.
func TestLogTailFromRollback(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	spec := api.ProjectSpec{Project: "demo", Image: "registry.example.com/demo:1",
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if _, err := s.ApplyProject(ctx, api.DefaultOrg, spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Submit(ctx, api.DefaultOrg, store.Submission{Actor: "alice",
		Request: api.SubmitRequest{Project: "demo", Scope: "unit", Commit: strings.Repeat("a", 40)}})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Job.ID
	f, err := os.OpenFile(s.logPath(api.DefaultOrg, id), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("JUNK FROM A ROLLED BACK WRITE\n")
	f.Close()

	if b, _, _, _ := s.ReadLog(ctx, api.DefaultOrg, id, 0, 1<<20); strings.Contains(string(b), "JUNK") {
		t.Fatalf("uncommitted bytes are visible: %q", b)
	}
	if _, err := s.Cancel(ctx, api.DefaultOrg, id, "", "alice", true); err != nil {
		t.Fatal(err)
	}
	b, _, size, err := s.ReadLog(ctx, api.DefaultOrg, id, 0, 1<<20)
	if err != nil || strings.Contains(string(b), "JUNK") || !strings.Contains(string(b), "cancelled by alice") || int64(len(b)) != size {
		t.Fatalf("log after append: %q (size %d) %v", b, size, err)
	}
}
