package sqlite

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Images built from project repositories: one row per key and platform. Submit adds the rows a
// job needs; a machine's job takes the build lease (lease_machine, lease_job, lease_id: the
// job's own lease), uploads the image and marks it built (built_at, size, sha256); loads and
// submits move last_used, which the retention reads.
//
// The build lease lives exactly as long as the holder's job lease: while that job is running
// on that machine under that lease, unexpired. So a job that ends, is requeued or misses its
// heartbeats frees it with no bookkeeping of its own, and those job changes wake the waiters.

// imageCols are the columns scanImage reads; holder_expires is the holder job's lease expiry
// (0 when the job no longer holds that lease).
const imageCols = `project, key, platform, tag, size, sha256, built_by, built_job, built_at, created_at, last_used, image_ids, file,
	lease_machine, COALESCE((SELECT j.lease_expires FROM jobs j WHERE j.id = images.lease_job AND j.state = 'running'
		AND j.machine = images.lease_machine AND j.lease_id = images.lease_id), 0)`

func scanImage(sc interface{ Scan(...any) error }, now time.Time) (api.Image, error) {
	var im api.Image
	var builtAt, created, used, holderExpires int64
	var leaseMachine, ids string
	err := sc.Scan(&im.Project, &im.Key, &im.Platform, &im.Tag, &im.Size, &im.SHA256, &im.BuiltBy, &im.BuiltJob,
		&builtAt, &created, &used, &ids, &im.File, &leaseMachine, &holderExpires)
	if err != nil {
		return im, err
	}
	if ids != "" {
		im.ImageIDs = strings.Split(ids, ",")
	}
	im.CreatedAt, im.LastUsed = fromMs(created), fromMs(used)
	switch {
	case builtAt > 0:
		im.State = api.ImageBuilt
		at := fromMs(builtAt)
		im.BuiltAt = &at
	case holderExpires > ms(now):
		im.State, im.BuildingOn = api.ImageBuilding, leaseMachine
	default:
		im.State = api.ImageMissing
	}
	return im, nil
}

// queryImages runs a SELECT of imageCols and scans every row.
func queryImages(ctx context.Context, q querier, now time.Time, query string, args ...any) ([]api.Image, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+imageCols+` FROM images WHERE `+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Image{}
	for rows.Next() {
		im, err := scanImage(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// wantImages records the images a new job needs (every platform of each of its builds), and
// that they were just used.
func (t *txn) wantImages(ctx context.Context, org string, spec api.JobSpec) error {
	for _, b := range spec.Builds() {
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

func getImage(ctx context.Context, q querier, now time.Time, org, key, platform string) (api.Image, error) {
	ims, err := queryImages(ctx, q, now, `org = ? AND key = ? AND platform = ?`, org, key, platform)
	if err == nil && len(ims) == 0 {
		err = api.E(api.CodeNotFound, "images.list", "no job asks for image %s on %s", key, platform)
	}
	if err != nil {
		return api.Image{}, err
	}
	return ims[0], nil
}

func (s *Store) Image(ctx context.Context, org, key, platform string) (api.Image, error) {
	return getImage(ctx, s.db, s.now(), org, key, platform)
}

// holds reports whether machine's job holds the image's build lease right now.
func (t *txn) holds(ctx context.Context, org, key, platform, machine, job string) (bool, error) {
	var n int
	err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM images i JOIN jobs j ON j.id = i.lease_job
		WHERE i.org = ? AND i.key = ? AND i.platform = ? AND i.lease_machine = ? AND i.lease_job = ?
		AND j.state = 'running' AND j.machine = i.lease_machine AND j.lease_id = i.lease_id AND j.lease_expires > ?`,
		org, key, platform, machine, job, ms(t.now)).Scan(&n)
	return n > 0, err
}

func (s *Store) LeaseImage(ctx context.Context, org, key, platform, machine, job, lease string) error {
	return s.tx(ctx, func(t *txn) error {
		im, err := getImage(ctx, t, t.now, org, key, platform)
		if err != nil {
			return err
		}
		switch {
		case im.State == api.ImageBuilt:
			return api.E(api.CodeConflict, "machine.image_get", "image %s is already built", im.Tag)
		case im.State == api.ImageBuilding:
			mine, err := t.holds(ctx, org, key, platform, machine, job)
			if err != nil || mine {
				return err
			}
			return api.E(api.CodeImageBuilding, "machine.image_get with wait_ms", "image %s is building on %s", im.Tag, im.BuildingOn)
		}
		t.changed = true
		_, err = t.ExecContext(ctx, `UPDATE images SET lease_machine = ?, lease_job = ?, lease_id = ?
			WHERE org = ? AND key = ? AND platform = ?`, machine, job, lease, org, key, platform)
		return err
	})
}

func (s *Store) ReleaseImage(ctx context.Context, org, key, platform, machine, job string) error {
	return s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE images SET lease_machine = '', lease_job = '', lease_id = ''
			WHERE org = ? AND key = ? AND platform = ? AND lease_machine = ? AND lease_job = ?`, org, key, platform, machine, job)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		t.changed = n > 0 // waiters retry at once
		return nil
	})
}

func (s *Store) ImageBuilt(ctx context.Context, org, key, platform, machine, job string, up store.Upload) (api.Image, error) {
	var im api.Image
	err := s.tx(ctx, func(t *txn) error {
		ok, err := t.holds(ctx, org, key, platform, machine, job)
		if err != nil {
			return err
		}
		if !ok {
			return api.E(api.CodeConflict, "machine.image_lease", "%s does not hold the build lease of image %s on %s (its job ended or lost its lease)", machine, key, platform)
		}
		if _, err := t.ExecContext(ctx, `UPDATE images SET size = ?, sha256 = ?, image_ids = ?, file = ?, built_by = ?, built_job = ?,
			built_at = ?, last_used = ?, lease_machine = '', lease_job = '', lease_id = '' WHERE org = ? AND key = ? AND platform = ?`,
			up.Size, up.SHA256, strings.Join(up.ImageIDs, ","), up.File, machine, job, ms(t.now), ms(t.now), org, key, platform); err != nil {
			return err
		}
		if im, err = getImage(ctx, t, t.now, org, key, platform); err != nil {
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
		im, err := getImage(ctx, t, t.now, org, key, platform)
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
	q, args := `org = ?`, []any{org}
	if project != "" {
		q, args = q+` AND project = ?`, append(args, project)
	}
	return queryImages(ctx, s.db, s.now(), q+` ORDER BY project, last_used DESC, key, platform`, args...)
}

func (s *Store) DeleteImages(ctx context.Context, org, key, platform, actor string) ([]api.Image, error) {
	var out []api.Image
	err := s.tx(ctx, func(t *txn) error {
		q, args := `org = ? AND key = ? AND built_at > 0`, []any{org, key}
		if platform != "" {
			q, args = q+` AND platform = ?`, append(args, platform)
		}
		var err error
		if out, err = queryImages(ctx, t, t.now, q, args...); err != nil {
			return err
		}
		for _, im := range out {
			if _, err := t.ExecContext(ctx, `UPDATE images SET size = 0, sha256 = '', image_ids = '', file = '', built_by = '', built_job = '', built_at = 0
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

// inUseImages is the image keys of the org's unfinished jobs (queued or running): retention and
// the quota leave them alone, since those jobs still need them.
func (t *txn) inUseImages(ctx context.Context, org string) (map[string]bool, error) {
	rows, err := t.QueryContext(ctx, `SELECT spec FROM jobs WHERE org = ? AND state IN ('queued', 'running')`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := map[string]bool{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		for _, b := range fromJSON[api.JobSpec](spec).Builds() {
			for _, k := range b.Keys {
				keys[k] = true
			}
		}
	}
	return keys, rows.Err()
}

// RetainImages removes the images last used before `before`, except the keep most recently used
// keys of each project on each platform (keys differ per platform), images being built and
// images an unfinished job needs. It returns the removed rows (the server deletes their files).
func (s *Store) RetainImages(ctx context.Context, org string, before time.Time, keep int) ([]api.Image, error) {
	var out []api.Image
	err := s.tx(ctx, func(t *txn) error {
		all, err := queryImages(ctx, t, t.now, `org = ? ORDER BY project, platform, last_used DESC, key`, org)
		if err != nil {
			return err
		}
		inUse, err := t.inUseImages(ctx, org)
		if err != nil {
			return err
		}
		n, group := 0, ""
		for _, im := range all {
			if g := im.Project + "\x00" + im.Platform; g != group {
				n, group = 0, g
			}
			if n++; n <= keep || !im.LastUsed.Before(before) || im.State == api.ImageBuilding || inUse[im.Key] {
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

// EvictImages forgets stored images, least recently used first, until the built images of the
// org take at most maxTotal bytes; images an unfinished job needs and the one just stored
// (keepKey on keepPlatform) stay. Evicted images are missing again (the next job that needs one
// builds it); it returns them as they were, for the server to delete their files.
func (s *Store) EvictImages(ctx context.Context, org string, maxTotal int64, keepKey, keepPlatform string) ([]api.Image, error) {
	var out []api.Image
	err := s.tx(ctx, func(t *txn) error {
		built, err := queryImages(ctx, t, t.now, `org = ? AND built_at > 0 ORDER BY last_used, key, platform`, org)
		if err != nil {
			return err
		}
		var total int64
		for _, im := range built {
			total += im.Size
		}
		if total <= maxTotal {
			return nil
		}
		inUse, err := t.inUseImages(ctx, org)
		if err != nil {
			return err
		}
		for _, im := range built {
			if total <= maxTotal {
				break
			}
			if inUse[im.Key] || (im.Key == keepKey && im.Platform == keepPlatform) {
				continue
			}
			if _, err := t.ExecContext(ctx, `UPDATE images SET size = 0, sha256 = '', image_ids = '', file = '', built_by = '', built_job = '', built_at = 0
				WHERE org = ? AND key = ? AND platform = ?`, org, im.Key, im.Platform); err != nil {
				return err
			}
			if err := t.record(ctx, imageEvent(api.EvImageDeleted, "", org, "", "", im)); err != nil {
				return err
			}
			total -= im.Size
			out = append(out, im)
		}
		return nil
	})
	return out, err
}
