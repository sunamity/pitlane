package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (s *Store) StartDevicePairing(ctx context.Context, org string, p store.DevicePairing) error {
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM device_pairings WHERE expires_at <= ?`, ms(t.now)); err != nil {
			return err
		}
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_pairings WHERE org = ? AND person = ?`, org, p.Person).Scan(&n); err != nil {
			return err
		}
		if n >= store.MaxDevicePairings {
			return api.E(api.CodeConflict, "use one of the codes shown, or wait until they expire",
				"%s has %d pairing codes waiting; at most %d", p.Person, n, store.MaxDevicePairings)
		}
		_, err := t.ExecContext(ctx, `INSERT INTO device_pairings (code_hash, org, person, scopes, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			p.CodeHash, org, p.Person, toJSON(p.Scopes), ms(p.CreatedAt), ms(p.ExpiresAt))
		return err
	})
}

func (s *Store) PairDevice(ctx context.Context, org, codeHash string, d api.Device, tokenHash string) (api.Device, error) {
	err := s.tx(ctx, func(t *txn) error {
		var scopes string
		var expires int64
		err := t.QueryRowContext(ctx, `DELETE FROM device_pairings WHERE org = ? AND code_hash = ? RETURNING person, scopes, expires_at`, org, codeHash).
			Scan(&d.Person, &scopes, &expires)
		if errors.Is(err, sql.ErrNoRows) || err == nil && expires <= ms(t.now) {
			return api.E(api.CodeNotFound, "start pairing again in the web UI (Settings › Devices)", "unknown, used or expired pairing code")
		}
		if err != nil {
			return err
		}
		d.Scopes = fromJSON[[]string](scopes)
		d.TokenName = api.DeviceTokenPrefix + d.ID
		d.CreatedAt = fromMs(ms(t.now))
		if err := t.insertToken(ctx, api.Token{Org: org, Name: d.TokenName, Scopes: d.Scopes}, tokenHash, "", d.Person); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO devices (org, id, name, platform, person, token_name, scopes, created_at, notify)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, org, d.ID, d.Name, d.Platform, d.Person, d.TokenName, scopes, ms(t.now), toJSON(d.Notify)); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvDevicePaired, Actor: d.Person,
			Data: map[string]any{"device": d.ID, "name": d.Name, "platform": d.Platform, "scopes": d.Scopes}})
	})
	return d, err
}

const deviceCols = `id, name, platform, person, token_name, scopes, created_at, last_seen, push_env, push_at, notify`

func scanDevice(sc interface{ Scan(...any) error }) (api.Device, error) {
	var d api.Device
	var scopes, env, notify string
	var created int64
	var seen, pushAt sql.NullInt64
	if err := sc.Scan(&d.ID, &d.Name, &d.Platform, &d.Person, &d.TokenName, &scopes, &created, &seen, &env, &pushAt, &notify); err != nil {
		return d, err
	}
	d.Scopes, d.Notify = fromJSON[[]string](scopes), fromJSON[api.DeviceNotify](notify)
	d.CreatedAt, d.LastSeen = fromMs(created), fromNullMs(seen)
	if pushAt.Valid {
		d.Push = &api.DevicePush{Env: env, RegisteredAt: fromMs(pushAt.Int64)}
	}
	return d, nil
}

func (s *Store) Devices(ctx context.Context, org string) ([]api.Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE org = ? ORDER BY created_at, id`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Device{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) DeviceByToken(ctx context.Context, org, tokenName string) (api.Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE org = ? AND token_name = ?`, org, tokenName))
	if errors.Is(err, sql.ErrNoRows) {
		return d, notFound("device of token", tokenName, "devices.list")
	}
	return d, err
}

func (s *Store) UpdateDevice(ctx context.Context, org, id string, ch store.DeviceChange) (api.Device, error) {
	var d api.Device
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE devices SET last_seen = ? WHERE org = ? AND id = ?`, ms(ch.Seen), org, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("device", id, "devices.list")
		}
		if ch.PushToken != nil {
			tok := strings.TrimSpace(*ch.PushToken)
			var at any // NULL: no registration
			env := ""
			if tok != "" {
				at, env = ms(ch.Seen), ch.PushEnv
			}
			// A push token names one app on one phone: a re-paired phone takes it from its
			// earlier device of the same person, which would otherwise be notified twice.
			if tok != "" {
				if _, err := t.ExecContext(ctx, `UPDATE devices SET push_token = '', push_env = '', push_at = NULL
					WHERE org = ? AND push_token = ? AND id != ? AND person = (SELECT person FROM devices WHERE org = ? AND id = ?)`,
					org, tok, id, org, id); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE devices SET push_token = ?, push_env = ?, push_at = ? WHERE org = ? AND id = ?`,
				tok, env, at, org, id); err != nil {
				return err
			}
		}
		if ch.Notify != nil {
			if _, err := t.ExecContext(ctx, `UPDATE devices SET notify = ? WHERE org = ? AND id = ?`, toJSON(*ch.Notify), org, id); err != nil {
				return err
			}
		}
		d, err = scanDevice(t.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE org = ? AND id = ?`, org, id))
		return err
	})
	return d, err
}

func (s *Store) RevokeDevice(ctx context.Context, org, id, actor string) error {
	return s.tx(ctx, func(t *txn) error {
		var name, tokenName string
		err := t.QueryRowContext(ctx, `SELECT name, token_name FROM devices WHERE org = ? AND id = ?`, org, id).Scan(&name, &tokenName)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("device", id, "devices.list")
		}
		if err != nil {
			return err
		}
		if err := t.deleteDevice(ctx, org, tokenName, actor); err != nil {
			return err
		}
		if err := t.deleteTokenRows(ctx, org, tokenName); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvTokenRevoked, Actor: actor, Data: map[string]any{"name": tokenName}})
	})
}

// deletePersonDevices deletes the devices a person paired, with their tokens, and the person's
// waiting pairing codes: a token made later under the same name must not take them over.
func (t *txn) deletePersonDevices(ctx context.Context, org, person, actor string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM device_pairings WHERE org = ? AND person = ? COLLATE NOCASE`, org, person); err != nil {
		return err
	}
	rows, err := t.QueryContext(ctx, `SELECT token_name FROM devices WHERE org = ? AND person = ? COLLATE NOCASE`, org, person)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, n := range names {
		if err := t.deleteDevice(ctx, org, n, actor); err != nil {
			return err
		}
		if err := t.deleteTokenRows(ctx, org, n); err != nil && !api.IsCode(err, api.CodeNotFound) {
			return err
		}
		if err := t.emit(ctx, api.Event{Org: org, Type: api.EvTokenRevoked, Actor: actor, Data: map[string]any{"name": n}}); err != nil {
			return err
		}
	}
	return nil
}

// deleteDevice deletes the device of a token, if it has one, and records that.
func (t *txn) deleteDevice(ctx context.Context, org, tokenName, actor string) error {
	var id, name string
	err := t.QueryRowContext(ctx, `DELETE FROM devices WHERE org = ? AND token_name = ? RETURNING id, name`, org, tokenName).Scan(&id, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvDeviceRevoked, Actor: actor, Data: map[string]any{"device": id, "name": name}})
}
