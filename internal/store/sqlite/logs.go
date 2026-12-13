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
	return t.writeLog(ctx, org, id, int64(len(b)), func(f *os.File, at int64) error {
		_, err := f.WriteAt(b, at)
		return err
	})
}

func (t *txn) copyLog(ctx context.Context, org, id, from string) error {
	var n int64
	if err := t.QueryRowContext(ctx, `SELECT log_size FROM jobs WHERE id = ?`, from).Scan(&n); err != nil {
		return err
	}
	src, err := os.Open(t.s.logPath(org, from))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	return t.writeLog(ctx, org, id, n, func(f *os.File, at int64) error {
		if _, err := f.Seek(at, io.SeekStart); err != nil {
			return err
		}
		_, err := io.CopyN(f, src, n)
		return err
	})
}

func (t *txn) writeLog(ctx context.Context, org, id string, n int64, write func(f *os.File, at int64) error) error {
	if n == 0 {
		return nil
	}
	var size int64
	if err := t.QueryRowContext(ctx, `SELECT log_size FROM jobs WHERE id = ?`, id).Scan(&size); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET log_size = log_size + ? WHERE id = ?`, n, id); err != nil {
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
	if err := write(f, size); err != nil {
		f.Close()
		return err
	}
	t.changed = true
	return f.Close()
}

// appendMachineLog appends bytes a machine sent, keeping the job's log within limit bytes (the
// log_max setting). The first write that would cross it keeps what fits and adds one
// "[pitlane] log truncated" line; later machine bytes are counted in log_dropped and not stored.
// The server's own lines (marker) are always written, so a job's final state stays in its log.
func (t *txn) appendMachineLog(ctx context.Context, org, id string, b []byte, limit int64) error {
	if len(b) == 0 {
		return nil
	}
	var size, dropped int64
	if err := t.QueryRowContext(ctx, `SELECT log_size, log_dropped FROM jobs WHERE id = ?`, id).Scan(&size, &dropped); err != nil {
		return err
	}
	if dropped == 0 && size+int64(len(b)) <= limit {
		return t.appendLog(ctx, org, id, b)
	}
	keep := int64(0)
	if dropped == 0 {
		keep = min(int64(len(b)), max(limit-size, 0))
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET log_dropped = log_dropped + ? WHERE id = ?`, int64(len(b))-keep, id); err != nil {
		return err
	}
	if dropped > 0 {
		t.changed = true // heartbeats still move the job's state forward for waiters
		return nil
	}
	if err := t.appendLog(ctx, org, id, b[:keep]); err != nil {
		return err
	}
	tail := ""
	if keep > 0 && b[keep-1] != '\n' {
		tail = "\n"
	}
	return t.appendLog(ctx, org, id, []byte(tail+fmt.Sprintf("[pitlane] log truncated at %d bytes (log_max); further output of this job is dropped. Write large reports to $PITLANE_OUT.\n", limit)))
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
