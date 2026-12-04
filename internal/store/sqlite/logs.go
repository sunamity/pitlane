package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func (s *Store) logPath(org, id string) string { return filepath.Join(s.logDir, org, id+".log") }

// appendLog appends to a job's log. The database's log_size is the truth: the file is cut back
// to it before writing, so bytes left by a transaction that rolled back after its write are
// overwritten instead of duplicated. Callers fence first.
func (t *txn) appendLog(ctx context.Context, org, id string, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	var size int64
	if err := t.QueryRowContext(ctx, `SELECT log_size FROM jobs WHERE id = ?`, id).Scan(&size); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET log_size = log_size + ? WHERE id = ?`, len(b), id); err != nil {
		return err
	}
	path := t.s.logPath(org, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	if _, err := f.WriteAt(b, size); err != nil {
		f.Close()
		return err
	}
	t.changed = true
	return f.Close()
}

// marker writes one of the server's own log lines.
func (t *txn) marker(ctx context.Context, org, id, format string, a ...any) error {
	return t.appendLog(ctx, org, id, []byte("[pitlane] "+fmt.Sprintf(format, a...)+"\n"))
}

// readLogFile reads up to max bytes from offset, never past size (the committed log size).
func (s *Store) readLogFile(org, id string, offset, max, size int64) ([]byte, int64, error) {
	f, err := os.Open(s.logPath(org, id))
	if errors.Is(err, fs.ErrNotExist) {
		return []byte{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if offset >= size || offset < 0 {
		return []byte{}, size, nil
	}
	n := min(size-offset, max)
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, offset); err != nil && !errors.Is(err, io.EOF) {
		return nil, size, err
	}
	return buf, size, nil
}
