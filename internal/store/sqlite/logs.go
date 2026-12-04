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

// appendLog appends to a job's log file and its recorded size. Callers fence first; the file write
// comes last in the transaction so a failed write rolls the bookkeeping back.
func (t *txn) appendLog(ctx context.Context, org, id string, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET log_size = log_size + ? WHERE id = ?`, len(b), id); err != nil {
		return err
	}
	path := t.s.logPath(org, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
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

func (s *Store) readLogFile(org, id string, offset, max int64) ([]byte, int64, error) {
	f, err := os.Open(s.logPath(org, id))
	if errors.Is(err, fs.ErrNotExist) {
		return []byte{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := st.Size()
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
