package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (s *Store) Authenticate(ctx context.Context, org, hash string) (store.Principal, error) {
	p := store.Principal{Org: org}
	var scopes string
	err := s.db.QueryRowContext(ctx, `SELECT name, scopes, machine FROM tokens WHERE org = ? AND hash = ?`, org, hash).
		Scan(&p.Name, &scopes, &p.Machine)
	if errors.Is(err, sql.ErrNoRows) {
		return p, api.E(api.CodeUnauthorized, "check the token (Authorization: Bearer <token>)", "unknown or revoked token")
	}
	p.Scopes = fromJSON[[]string](scopes)
	return p, err
}

func (s *Store) CreateToken(ctx context.Context, org, name string, scopes []string, hash, actor string) (api.Token, error) {
	if !store.ValidName(name) {
		return api.Token{}, api.E(api.CodeBadRequest, "", "token name %q must match ^[a-z0-9][a-z0-9-_.]{0,62}$", name)
	}
	if len(scopes) == 0 {
		return api.Token{}, api.E(api.CodeBadRequest, "", "a token needs at least one scope (read, submit, operate, admin)")
	}
	for _, sc := range scopes {
		if api.ScopeRank(sc) < 0 {
			return api.Token{}, api.E(api.CodeBadRequest, "", "scope %q cannot be granted here (read, submit, operate, admin)", sc)
		}
	}
	tok := api.Token{Org: org, Name: name, Scopes: slices.Compact(slices.Sorted(slices.Values(scopes)))}
	err := s.tx(ctx, func(t *txn) error {
		tok.CreatedAt = fromMs(ms(t.now))
		return t.insertToken(ctx, tok, hash, "", actor)
	})
	return tok, err
}

func (t *txn) insertToken(ctx context.Context, tok api.Token, hash, machine, actor string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO tokens (org, name, hash, scopes, machine, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		tok.Org, tok.Name, hash, toJSON(tok.Scopes), machine, ms(t.now))
	if isUnique(err) {
		return api.E(api.CodeConflict, "tokens.list", "a token named %q already exists", tok.Name)
	}
	if err != nil {
		return err
	}
	return t.emit(ctx, api.Event{Org: tok.Org, Type: api.EvTokenCreated, Actor: actor, Machine: machine,
		Data: map[string]any{"name": tok.Name, "scopes": tok.Scopes}})
}

func (s *Store) ListTokens(ctx context.Context, org string) ([]api.Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, scopes, created_at FROM tokens WHERE org = ? ORDER BY name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Token{}
	for rows.Next() {
		tok := api.Token{Org: org}
		var scopes string
		var created int64
		if err := rows.Scan(&tok.Name, &scopes, &created); err != nil {
			return nil, err
		}
		tok.Scopes, tok.CreatedAt = fromJSON[[]string](scopes), fromMs(created)
		out = append(out, tok)
	}
	return out, rows.Err()
}

func (s *Store) RevokeToken(ctx context.Context, org, name, actor string) error {
	return s.tx(ctx, func(t *txn) error {
		if err := t.deleteTokenRows(ctx, org, name); err != nil {
			return err
		}
		if err := t.deleteDevice(ctx, org, name, actor); err != nil { // a device's token: the device goes too
			return err
		}
		if err := t.deletePersonDevices(ctx, org, name, actor); err != nil { // a person's: their devices go too
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvTokenRevoked, Actor: actor, Data: map[string]any{"name": name}})
	})
}

// deleteTokenRows deletes a token and its web sessions (not_found without the token).
func (t *txn) deleteTokenRows(ctx context.Context, org, name string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash IN (SELECT hash FROM tokens WHERE org = ? AND name = ?)`, org, name); err != nil {
		return err
	}
	res, err := t.ExecContext(ctx, `DELETE FROM tokens WHERE org = ? AND name = ?`, org, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("token", name, "tokens.list")
	}
	return nil
}

func (s *Store) HasScope(ctx context.Context, org, scope string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT scopes FROM tokens WHERE org = ?`, org)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var scopes string
		if err := rows.Scan(&scopes); err != nil {
			return false, err
		}
		if slices.Contains(fromJSON[[]string](scopes), scope) {
			return true, nil
		}
	}
	return false, rows.Err()
}
