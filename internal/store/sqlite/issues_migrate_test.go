package sqlite

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// issuesV060 is the issues table as v0.6.0 created it.
const issuesV060 = `
CREATE TABLE issues (
	org TEXT NOT NULL, project TEXT NOT NULL, number INTEGER NOT NULL, title TEXT NOT NULL, body TEXT NOT NULL,
	status TEXT NOT NULL, priority TEXT NOT NULL, labels TEXT NOT NULL, assignee TEXT NOT NULL, created_by TEXT NOT NULL,
	created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, closed_at INTEGER, ext_system TEXT NOT NULL, ext_id TEXT NOT NULL,
	ext_url TEXT NOT NULL, revision INTEGER NOT NULL, comments INTEGER NOT NULL, seq INTEGER NOT NULL,
	PRIMARY KEY (org, project, number));
CREATE INDEX issues_status ON issues (org, project, status);
CREATE UNIQUE INDEX issues_external ON issues (org, project, ext_system, ext_id) WHERE ext_id != '';
`

// A database v0.6.0 created opens with its issues indexed for lists (backfilled from their
// rows), filters and pages work on them, and its schema ends as a new database's.
func TestOpenMigratesIssues(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DROP TABLE issues`)
	exec(issuesV060)
	exec(`INSERT INTO issue_projects (org, project, key, next_number) VALUES ('default', 'web-app', 'WEB', 4)`)
	for _, r := range []struct {
		n                                         int
		title, status, priority, labels, assignee string
		updated                                   int64
	}{
		{1, "Dark mode toggle", api.IssueInProgress, api.PriorityUrgent, `["UI","web"]`, `{"kind":"agent","agent":"coder","session":"s1"}`, 3000},
		{2, "Crash on login", api.IssueTodo, api.PriorityNone, `[]`, `{"kind":"person","name":"Dev@Example.com"}`, 2000},
		{3, "Old idea", api.IssueDone, api.PriorityHigh, `["web"]`, ``, 1000},
	} {
		exec(`INSERT INTO issues (org, project, number, title, body, status, priority, labels, assignee, created_by, created_at, updated_at,
			closed_at, ext_system, ext_id, ext_url, revision, comments, seq) VALUES ('default', 'web-app', ?, ?, '', ?, ?, ?, ?, 'agent-tok', 1000, ?,
			NULL, '', '', '', 1, 0, 1)`, r.n, r.title, r.status, r.priority, r.labels, r.assignee, r.updated)
	}
	s.Close()

	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	var statusRank, priorityRank int
	var labels, kind, fold, search string
	if err := s.db.QueryRowContext(ctx, `SELECT status_rank, priority_rank, labels_fold, assignee_kind, assignee_fold, search FROM issues WHERE number = 1`).
		Scan(&statusRank, &priorityRank, &labels, &kind, &fold, &search); err != nil {
		t.Fatal(err)
	}
	wantStatus, wantPriority := store.IssueRank(api.IssueInProgress, api.PriorityUrgent)
	if statusRank != wantStatus || priorityRank != wantPriority || labels != toJSON(store.FoldLabels([]string{"UI", "web"})) || kind != api.AssignAgent ||
		fold != api.FoldName("coder") || search != store.IssueSearchText("WEB-1", "Dark mode toggle", []string{"UI", "web"}) {
		t.Fatalf("backfilled: %d %d %s %s %s %q", statusRank, priorityRank, labels, kind, fold, search)
	}
	list := func(f store.IssueFilter) ([]string, string) {
		t.Helper()
		l, err := s.Issues(ctx, "default", f)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, is := range l.Issues {
			keys = append(keys, is.Key)
		}
		return keys, l.Next
	}
	open, _ := store.IssueStatuses("open")
	for _, c := range []struct {
		f    store.IssueFilter
		want []string
	}{
		{store.IssueFilter{Statuses: open}, []string{"WEB-1", "WEB-2"}},
		{store.IssueFilter{}, []string{"WEB-1", "WEB-2", "WEB-3"}},
		{store.IssueFilter{Labels: []string{"ui"}}, []string{"WEB-1"}},
		{store.IssueFilter{Labels: []string{"WEB"}}, []string{"WEB-1", "WEB-3"}},
		{store.IssueFilter{Assignee: "dev@example.com"}, []string{"WEB-2"}},
		{store.IssueFilter{Assignee: "agent:Coder"}, []string{"WEB-1"}},
		{store.IssueFilter{Assignee: "none"}, []string{"WEB-3"}},
		{store.IssueFilter{Q: "crash"}, []string{"WEB-2"}},
		{store.IssueFilter{Q: "web-3"}, []string{"WEB-3"}},
		{store.IssueFilter{Priorities: []string{api.PriorityHigh}}, []string{"WEB-3"}},
	} {
		if got, _ := list(c.f); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.f, got, c.want)
		}
	}
	first, next := list(store.IssueFilter{Limit: 2})
	cur, err := store.ParseIssueCursor(next)
	if err != nil {
		t.Fatal(err)
	}
	rest, more := list(store.IssueFilter{Limit: 2, Cursor: &cur})
	if !slices.Equal(append(first, rest...), []string{"WEB-1", "WEB-2", "WEB-3"}) || more != "" {
		t.Fatalf("pages: %v %v %q", first, rest, more)
	}
	// Written after the migration: indexed as it is written.
	if _, err := s.UpdateIssue(ctx, "default", "web-app", 3, store.IssueChange{Title: ptrTo("Revived idea"), Status: ptrTo(api.IssueTodo)}, "owner"); err != nil {
		t.Fatal(err)
	}
	if got, _ := list(store.IssueFilter{Q: "revived", Statuses: open}); !slices.Equal(got, []string{"WEB-3"}) {
		t.Fatalf("after an update: %v", got)
	}

	// The same schema as a new database's.
	fresh, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "pitlane.db"), LogDir: filepath.Join(t.TempDir(), "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	schema := func(st *Store) []string {
		t.Helper()
		rows, err := st.db.QueryContext(ctx, `SELECT name || ' ' || type || ' ' || "notnull" || ' ' || COALESCE(dflt_value, '') || ' ' || pk FROM pragma_table_info('issues')
			UNION ALL SELECT name FROM sqlite_master WHERE tbl_name = 'issues' AND type = 'index' ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			rows.Scan(&v)
			out = append(out, v)
		}
		return out
	}
	if a, b := schema(s), schema(fresh); !slices.Equal(a, b) {
		t.Fatalf("migrated schema %v\nnew schema %v", a, b)
	}
}

// A key v0.6.0 claimed counts as claimed at the upgrade: no pull request merged before it closes
// issues. A key claimed later records its time.
func TestOpenMigratesIssueClaims(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE issue_projects`,
		`CREATE TABLE issue_projects (org TEXT NOT NULL, project TEXT NOT NULL, key TEXT NOT NULL, next_number INTEGER NOT NULL,
			PRIMARY KEY (org, project), UNIQUE (org, key))`,
		`INSERT INTO issue_projects (org, project, key, next_number) VALUES ('default', 'web-app', 'WEB', 4)`} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()
	before := time.Now().Add(-time.Second)
	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var claimed int64
	if err := s.db.QueryRowContext(ctx, `SELECT claimed_at FROM issue_projects WHERE project = 'web-app'`).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if at := fromMs(claimed); at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Fatalf("claimed_at after the upgrade: %v", at)
	}
}

func ptrTo[T any](v T) *T { return &v }
