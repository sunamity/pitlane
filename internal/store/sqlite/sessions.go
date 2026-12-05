package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Sessions are plain rows: they never emit events or wake waiters.

func (s *Store) CreateSession(ctx context.Context, org string, sess store.Session) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id_hash, org, token_hash, origin, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		sess.IDHash, org, sess.TokenHash, cmp.Or(sess.Origin, store.SessionFromToken), ms(sess.CreatedAt), ms(sess.ExpiresAt))
	return err
}

func (s *Store) Session(ctx context.Context, org, idHash string) (store.Session, error) {
	sess := store.Session{IDHash: idHash}
	var created, expires int64
	err := s.db.QueryRowContext(ctx, `SELECT token_hash, origin, created_at, expires_at FROM sessions WHERE org = ? AND id_hash = ?`, org, idHash).
		Scan(&sess.TokenHash, &sess.Origin, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, api.E(api.CodeUnauthorized, "log in again", "unknown or expired session")
	}
	sess.CreatedAt, sess.ExpiresAt = fromMs(created), fromMs(expires)
	return sess, err
}

func (s *Store) ExtendSession(ctx context.Context, org, idHash string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE org = ? AND id_hash = ?`, ms(expires), org, idHash)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, org, idHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE org = ? AND id_hash = ?`, org, idHash)
	return err
}

func (s *Store) DeleteExpiredSessions(ctx context.Context, org string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE org = ? AND expires_at <= ?`, org, ms(now))
	return err
}
