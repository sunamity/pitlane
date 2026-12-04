package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Images built from project repositories: one row per key and platform. Submit adds the rows a
// job needs; a machine leases the build (lease_*), uploads the image and marks it built
// (built_at, size, sha256); loads and submits move last_used, which the retention reads.

const imageCols = `project, key, platform, tag, size, sha256, built_by, built_job, built_at, created_at, last_used,
	lease_machine, lease_expires`

func (t *txn) scanImage(sc interface{ Scan(...any) error }) (api.Image, error) {
	return scanImage(sc, t.now)
}

func scanImage(sc interface{ Scan(...any) error }, now time.Time) (api.Image, error) {
	var im api.Image
	var builtAt, created, used, leaseExp int64
	var leaseMachine string
	err := sc.Scan(&im.Project, &im.Key, &im.Platform, &im.Tag, &im.Size, &im.SHA256, &im.BuiltBy, &im.BuiltJob,
		&builtAt, &created, &used, &leaseMachine, &leaseExp)
	if err != nil {
		return im, err
	}
	im.CreatedAt, im.LastUsed = fromMs(created), fromMs(used)
	switch {
	case builtAt > 0:
		im.State = api.ImageBuilt
		at := fromMs(builtAt)
		im.BuiltAt = &at
	case leaseExp > ms(now):
		im.State, im.BuildingOn = api.ImageBuilding, leaseMachine
	default:
		im.State = api.ImageMissing
	}
	return im, nil
}

// wantImages records the images a new job needs (every platform of each of its builds), and
// that they were just used.
func (t *txn) wantImages(ctx context.Context, org string, spec api.JobSpec) error {
	for _, b := range store.ImageBuilds(spec) {
		for _, p := range slices.Sorted(maps.Keys(b.Keys)) {
			_, err := t.ExecContext(ctx, `INSERT INTO images (org, key, platform, project, tag, created_at, last_used)
				VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (org, key, platform) DO UPDATE SET last_used = excluded.last_used`,
				org, b.Keys[p], p, b.Project, b.Tag(p), ms(t.now), ms(t.now))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *txn) image(ctx context.Context, org, key, platform string) (api.Image, error) {
	im, err := t.scanImage(t.QueryRowContext(ctx, `SELECT `+imageCols+` FROM images WHERE org = ? AND key = ? AND platform = ?`, org, key, platform))
	if errors.Is(err, sql.ErrNoRows) {
		return im, api.E(api.CodeNotFound, "images.list", "no job asks for image %s on %s", key, platform)
	}
	return im, err
}

func (s *Store) Image(ctx context.Context, org, key, platform string) (api.Image, error) {
	var im api.Image
	err := s.tx(ctx, func(t *txn) (err error) {
		im, err = t.image(ctx, org, key, platform)
		return err
	})
	return im, err
}

// holds reports whether machine's job holds the image's build lease right now.
func (t *txn) holds(ctx context.Context, org, key, platform, machine, job string) (bool, error) {
	var n int
	err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE org = ? AND key = ? AND platform = ? AND lease_machine = ?
		AND lease_job = ? AND lease_expires > ?`, org, key, platform, machine, job, ms(t.now)).Scan(&n)
	return n > 0, err
}

func (s *Store) LeaseImage(ctx context.Context, org, key, platform, machine, job string, ttl time.Duration) (api.Image, error) {
	var im api.Image
	err := s.tx(ctx, func(t *txn) (err error) {
		if im, err = t.image(ctx, org, key, platform); err != nil {
			return err
		}
		mine, err := t.holds(ctx, org, key, platform, machine, job)
		if err != nil {
			return err
		}
		switch {
		case im.State == api.ImageBuilt:
			return api.E(api.CodeConflict, "machine.image_get", "image %s is already built", im.Tag)
		case im.State == api.ImageBuilding && !mine:
			return api.E(api.CodeImageBuilding, "machine.image_get with wait_ms", "image %s is building on %s", im.Tag, im.BuildingOn)
		}
		if _, err := t.ExecContext(ctx, `UPDATE images SET lease_machine = ?, lease_job = ?, lease_expires = ?
			WHERE org = ? AND key = ? AND platform = ?`, machine, job, ms(t.now.Add(ttl)), org, key, platform); err != nil {
			return err
		}
		t.changed = true
		im.State, im.BuildingOn = api.ImageBuilding, machine
		return nil
	})
	return im, err
}

// renewImageLeases extends the build leases a job's machine holds: the job's heartbeat.
func (t *txn) renewImageLeases(ctx context.Context, org, machine, job string, ttl time.Duration) error {
	_, err := t.ExecContext(ctx, `UPDATE images SET lease_expires = ? WHERE org = ? AND lease_machine = ? AND lease_job = ?
		AND lease_expires > ?`, ms(t.now.Add(ttl)), org, machine, job, ms(t.now))
	return err
}

func (s *Store) ReleaseImage(ctx context.Context, org, key, platform, machine, job string) error {
	return s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE images SET lease_machine = '', lease_job = '', lease_expires = 0
			WHERE org = ? AND key = ? AND platform = ? AND lease_machine = ? AND lease_job = ?`, org, key, platform, machine, job)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		t.changed = n > 0 // waiters retry at once
		return nil
	})
}

func (s *Store) ImageBuilt(ctx context.Context, org, key, platform, machine, job string, size int64, sum string) (api.Image, error) {
	var im api.Image
	err := s.tx(ctx, func(t *txn) error {
		ok, err := t.holds(ctx, org, key, platform, machine, job)
		if err != nil {
			return err
		}
		if !ok {
			return api.E(api.CodeConflict, "machine.image_lease", "%s does not hold the build lease of image %s on %s (expired or taken over)", machine, key, platform)
		}
		if _, err := t.ExecContext(ctx, `UPDATE images SET size = ?, sha256 = ?, built_by = ?, built_job = ?, built_at = ?,
			last_used = ?, lease_machine = '', lease_job = '', lease_expires = 0 WHERE org = ? AND key = ? AND platform = ?`,
			size, sum, machine, job, ms(t.now), ms(t.now), org, key, platform); err != nil {
			return err
		}
		if im, err = t.image(ctx, org, key, platform); err != nil {
			return err
		}
		return t.record(ctx, imageEvent(api.EvImageBuilt, store.MachineTokenPrefix+machine, org, machine, job, im))
	})
	return im, err
}

func (s *Store) ImageLoaded(ctx context.Context, org, key, platform, machine, job string) error {
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `UPDATE images SET last_used = ? WHERE org = ? AND key = ? AND platform = ?`,
			ms(t.now), org, key, platform); err != nil {
			return err
		}
		im, err := t.image(ctx, org, key, platform)
		if err != nil {
			return err
		}
		return t.record(ctx, imageEvent(api.EvImageLoaded, store.MachineTokenPrefix+machine, org, machine, job, im))
	})
}

func imageEvent(typ, actor, org, machine, job string, im api.Image) api.Event {
	data := map[string]any{"key": im.Key, "platform": im.Platform, "tag": im.Tag}
	if im.Size > 0 {
		data["size"] = im.Size
	}
	if im.BuiltBy != "" {
		data["built_by"] = im.BuiltBy
	}
	return api.Event{Org: org, Type: typ, Actor: actor, JobID: job, Machine: machine, Project: im.Project, Data: data}
}

func (s *Store) Images(ctx context.Context, org, project string) ([]api.Image, error) {
	q, args := `SELECT `+imageCols+` FROM images WHERE org = ?`, []any{org}
	if project != "" {
		q, args = q+` AND project = ?`, append(args, project)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY project, last_used DESC, key, platform`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Image{}
	now := s.now()
	for rows.Next() {
		im, err := scanImage(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

func (s *Store) DeleteImages(ctx context.Context, org, key, platform, actor string) ([]api.Image, error) {
	var out []api.Image
	err := s.tx(ctx, func(t *txn) error {
		q, args := `SELECT `+imageCols+` FROM images WHERE org = ? AND key = ? AND built_at > 0`, []any{org, key}
		if platform != "" {
			q, args = q+` AND platform = ?`, append(args, platform)
		}
		var err error
		if out, err = t.images(ctx, q, args...); err != nil {
			return err
		}
		for _, im := range out {
			if _, err := t.ExecContext(ctx, `UPDATE images SET size = 0, sha256 = '', built_by = '', built_job = '', built_at = 0
				WHERE org = ? AND key = ? AND platform = ?`, org, im.Key, im.Platform); err != nil {
				return err
			}
			if err := t.record(ctx, imageEvent(api.EvImageDeleted, actor, org, "", "", im)); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func (t *txn) images(ctx context.Context, q string, args ...any) ([]api.Image, error) {
	rows, err := t.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.Image
	for rows.Next() {
		im, err := t.scanImage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// RetainImages removes the images last used before `before`, except the keep most recently used
// keys of each project on each platform (keys differ per platform) and images being built. It
// returns the removed rows (the server deletes their files).
func (s *Store) RetainImages(ctx context.Context, org string, before time.Time, keep int) ([]api.Image, error) {
	var out []api.Image
	err := s.tx(ctx, func(t *txn) error {
		all, err := t.images(ctx, `SELECT `+imageCols+` FROM images WHERE org = ?
			ORDER BY project, platform, last_used DESC, key`, org)
		if err != nil {
			return err
		}
		n, group := 0, ""
		for _, im := range all {
			if g := im.Project + "\x00" + im.Platform; g != group {
				n, group = 0, g
			}
			if n++; n <= keep || !im.LastUsed.Before(before) || im.State == api.ImageBuilding {
				continue
			}
			if _, err := t.ExecContext(ctx, `DELETE FROM images WHERE org = ? AND key = ? AND platform = ?`, org, im.Key, im.Platform); err != nil {
				return err
			}
			out = append(out, im)
			if im.State == api.ImageBuilt {
				if err := t.record(ctx, imageEvent(api.EvImageDeleted, "", org, "", "", im)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return out, err
}
