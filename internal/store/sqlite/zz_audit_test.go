package sqlite

// TEMPORARY audit, not for commit: runs the conformance suite with every statement's query plan
// recorded, and prints those that scan a table.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	msqlite "modernc.org/sqlite"

	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/storetest"
)

var (
	auditMu    sync.Mutex
	auditPlans = map[string]string{} // query -> plan lines with SCAN
)

type auditConnector struct{ dsn string }

func (c auditConnector) Connect(context.Context) (driver.Conn, error) {
	inner, err := (&msqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &auditConn{inner}, nil
}
func (c auditConnector) Driver() driver.Driver { return &msqlite.Driver{} }

type auditConn struct{ driver.Conn }

func (c *auditConn) explain(ctx context.Context, q string, args []driver.NamedValue) {
	t := strings.TrimSpace(strings.ToUpper(q))
	if !(strings.HasPrefix(t, "SELECT") || strings.HasPrefix(t, "UPDATE") || strings.HasPrefix(t, "DELETE") || strings.HasPrefix(t, "INSERT") || strings.HasPrefix(t, "WITH")) {
		return
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args)
	if err != nil {
		return
	}
	defer rows.Close()
	var lines []string
	vals := make([]driver.Value, len(rows.Columns()))
	for rows.Next(vals) == nil {
		lines = append(lines, fmt.Sprint(vals[len(vals)-1]))
	}
	if strings.Contains(q, "jobs") {
		auditMu.Lock()
		auditPlans[strings.Join(strings.Fields(q), " ")] = strings.Join(lines, " | ")
		auditMu.Unlock()
	}
}

func (c *auditConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.explain(ctx, q, args)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}
func (c *auditConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.explain(ctx, q, args)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c *auditConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}
func (c *auditConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}

func TestZZAuditPlans(t *testing.T) {
	storetest.Run(t, func(t *testing.T, now func() time.Time, waiting store.WaitingFunc) store.Store {
		dir := t.TempDir()
		path := filepath.Join(dir, "pitlane.db")
		s, err := Open(context.Background(), Options{Path: path, LogDir: filepath.Join(dir, "logs"), Now: now, Waiting: waiting})
		if err != nil {
			t.Fatal(err)
		}
		s.db.Close()
		dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
		db := sql.OpenDB(auditConnector{dsn})
		db.SetMaxOpenConns(1)
		s.db = db
		t.Cleanup(func() { s.Close() })
		return s
	})
	var qs []string
	for q := range auditPlans {
		qs = append(qs, q)
	}
	sort.Strings(qs)
	var w io.Writer = os.Stdout
	if f, err := os.Create(os.Getenv("AUDIT_OUT")); err == nil {
		defer f.Close()
		w = f
	}
	for _, q := range qs {
		fmt.Fprintf(w, "PLAN %s\nSQL  %s\n\n", auditPlans[q], q)
	}
}
