package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// Synced caches (architecture §4, Caches). Before a job starts, the entries of each cache that
// declares `sync` that the server has and the machine's volume lacks are pulled; after a passed
// job, the entries the volume has and the server lacks are pushed. Neither ever fails the job.

// Bounds of one pull and one push, for all of a job's caches together.
const (
	cachePullTimeout = 5 * time.Minute
	cachePullMax     = 4 << 30
	cachePushTimeout = 5 * time.Minute
	cachePushMax     = 2 << 30
)

// cacheServer is the server side of a sync: the machine client.
type cacheServer interface {
	CacheList(ctx context.Context, jobID, lease, cache string) ([]api.CacheEntry, error)
	CacheGet(ctx context.Context, jobID, lease, cache, name string, w io.Writer) (int64, error)
	CachePut(ctx context.Context, jobID, lease, cache, name string, r io.Reader) (bool, error)
}

// cacheVolume is the machine side: the synced directory of one cache's volume. Install moves the
// files of a host directory into it (keeping what is there); Export copies named entries out.
type cacheVolume interface {
	List(ctx context.Context, c syncedCache) ([]api.CacheEntry, error)
	Install(ctx context.Context, c syncedCache, from string) error
	Export(ctx context.Context, c syncedCache, names []string, to string) error
}

// syncedCache is one cache of the job with sync: its name, its volume and the synced
// subdirectory of the volume.
type syncedCache struct {
	Name   string
	Volume string
	Sync   string
}

// cacheSync runs the pull and the push of one job.
type cacheSync struct {
	srv         cacheServer
	vol         cacheVolume
	jobID       string
	lease       string
	stage       string // host directory for files in transit
	logf        func(string, ...any)
	pullTimeout time.Duration
	pullMax     int64
	pushTimeout time.Duration
	pushMax     int64
}

// syncedCaches are the job's caches that sync, by name.
func syncedCaches(spec api.JobSpec, volume func(name string) string) []syncedCache {
	var out []syncedCache
	for _, name := range sortedKeys(spec.Caches) {
		if c := spec.Caches[name]; c.Sync != "" && !c.PerJob {
			out = append(out, syncedCache{Name: name, Volume: volume(name), Sync: c.Sync})
		}
	}
	return out
}

func (s *cacheSync) stageDir(c syncedCache, leaf string) string {
	return filepath.Join(s.stage, c.Name, leaf)
}

// Pull fetches what the volumes lack. Every problem is logged and the job runs colder.
func (s *cacheSync) Pull(ctx context.Context, caches []syncedCache) {
	if len(caches) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.pullTimeout)
	defer cancel()
	start := time.Now()
	left := s.pullMax
	for _, c := range caches {
		n, bytes, err := s.pull(ctx, c, &left)
		switch {
		case err != nil:
			s.logf("cache %s: pull stopped, the job runs colder: %v", c.Name, oneLine(err.Error()))
			if n > 0 {
				s.logf("cache %s: pulled %d entries (%s) in %s before that", c.Name, n, api.FormatSize(bytes), since(start))
			}
		case n > 0:
			s.logf("cache %s: pulled %d entries (%s) in %s", c.Name, n, api.FormatSize(bytes), since(start))
		default:
			s.logf("cache %s: up to date with the server", c.Name)
		}
	}
}

func (s *cacheSync) pull(ctx context.Context, c syncedCache, left *int64) (int, int64, error) {
	remote, err := s.srv.CacheList(ctx, s.jobID, s.lease, c.Name)
	if err != nil {
		return 0, 0, fmt.Errorf("list: %w", err)
	}
	local, err := s.vol.List(ctx, c)
	if err != nil {
		return 0, 0, fmt.Errorf("read the volume: %w", err)
	}
	have := map[string]bool{}
	for _, e := range local {
		have[e.Name] = true
	}
	dir := s.stageDir(c, "in")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return 0, 0, err
	}
	os.Chmod(dir, 0o777)
	var n int
	var total int64
	var fetchErr error
	for _, e := range remote {
		if have[e.Name] || !api.ValidCacheEntryName(e.Name) || e.Size > *left {
			continue
		}
		if ctx.Err() != nil {
			fetchErr = context.Cause(ctx)
			break
		}
		if err := s.download(ctx, c, e, dir); err != nil {
			fetchErr = fmt.Errorf("%s: %w", e.Name, err)
			break
		}
		n++
		total += e.Size
		*left -= e.Size
	}
	// What arrived is installed even when the pull stopped early, within a window of its own.
	ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer icancel()
	if n > 0 {
		if err := s.vol.Install(ictx, c, dir); err != nil {
			return 0, 0, fmt.Errorf("install: %w", err)
		}
	}
	os.RemoveAll(dir)
	return n, total, fetchErr
}

// download fetches one entry to dir/<name> through a temporary name, so only a whole file of
// the size the server listed is ever there.
func (s *cacheSync) download(ctx context.Context, c syncedCache, e api.CacheEntry, dir string) error {
	dst := filepath.Join(dir, filepath.FromSlash(e.Name))
	if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	got, err := s.srv.CacheGet(ctx, s.jobID, s.lease, c.Name, e.Name, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got != e.Size {
		return fmt.Errorf("got %d bytes, the server listed %d", got, e.Size)
	}
	os.Chmod(tmp.Name(), 0o666)
	return os.Rename(tmp.Name(), dst)
}

// Push uploads what the volumes have and the server lacks. Call it only after a passed job.
func (s *cacheSync) Push(ctx context.Context, caches []syncedCache) {
	if len(caches) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.pushTimeout)
	defer cancel()
	start := time.Now()
	left := s.pushMax
	for _, c := range caches {
		n, bytes, err := s.push(ctx, c, &left)
		switch {
		case err != nil:
			s.logf("cache %s: push stopped: %v", c.Name, oneLine(err.Error()))
			if n > 0 {
				s.logf("cache %s: pushed %d new entries (%s) in %s before that", c.Name, n, api.FormatSize(bytes), since(start))
			}
		case n > 0:
			s.logf("cache %s: pushed %d new entries (%s) in %s", c.Name, n, api.FormatSize(bytes), since(start))
		default:
			s.logf("cache %s: nothing new to push", c.Name)
		}
	}
}

func (s *cacheSync) push(ctx context.Context, c syncedCache, left *int64) (int, int64, error) {
	local, err := s.vol.List(ctx, c)
	if err != nil {
		return 0, 0, fmt.Errorf("read the volume: %w", err)
	}
	if len(local) == 0 {
		return 0, 0, nil
	}
	remote, err := s.srv.CacheList(ctx, s.jobID, s.lease, c.Name)
	if err != nil {
		return 0, 0, fmt.Errorf("list: %w", err)
	}
	have := map[string]bool{}
	for _, e := range remote {
		have[e.Name] = true
	}
	var names []string
	sizes := map[string]int64{}
	budget := *left
	for _, e := range local {
		if have[e.Name] || e.Size > budget {
			continue
		}
		budget -= e.Size
		names = append(names, e.Name)
		sizes[e.Name] = e.Size
	}
	if len(names) == 0 {
		return 0, 0, nil
	}
	slices.Sort(names)
	dir := s.stageDir(c, "out")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return 0, 0, err
	}
	os.Chmod(dir, 0o777)
	defer os.RemoveAll(dir)
	if err := s.vol.Export(ctx, c, names, dir); err != nil {
		return 0, 0, fmt.Errorf("export: %w", err)
	}
	var n int
	var total int64
	for _, name := range names {
		if ctx.Err() != nil {
			return n, total, context.Cause(ctx)
		}
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			continue // gone from the volume meanwhile
		}
		created, err := s.srv.CachePut(ctx, s.jobID, s.lease, c.Name, name, f)
		f.Close()
		if err != nil {
			return n, total, fmt.Errorf("%s: %w", name, err)
		}
		if created {
			n++
			total += sizes[name]
		}
		*left -= sizes[name]
	}
	return n, total, nil
}

func since(t time.Time) string { return time.Since(t).Round(100 * time.Millisecond).String() }

// helperCaches is cacheVolume over short-lived helper containers (`pitlane helper cache-*`) that
// mount the cache volume at /cache and the host staging directory at /stage.
type helperCaches struct {
	j   *job
	uid string // the job image's user, who owns what an install creates ("" root)
}

const (
	pathCacheVol = "/cache"
	pathStage    = "/stage"
)

// syncDir is the synced directory as the helper sees it.
func (h helperCaches) syncDir(c syncedCache) string { return path.Join(pathCacheVol, c.Sync) }

func (h helperCaches) mounts(c syncedCache, stage string, readonly bool) []docker.Mount {
	ms := []docker.Mount{{Type: "volume", Source: c.Volume, Target: pathCacheVol}}
	if stage != "" {
		ms = append(ms, docker.Mount{Type: "bind", Source: stage, Target: pathStage, ReadOnly: readonly})
	}
	return ms
}

func (h helperCaches) List(ctx context.Context, c syncedCache) ([]api.CacheEntry, error) {
	out, err := h.j.helper(ctx, h.mounts(c, "", false), "cache-list", "--dir", h.syncDir(c))
	if err != nil {
		return nil, err
	}
	var es []api.CacheEntry
	for _, line := range strings.Split(out, "\n") {
		size, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		n, perr := strconv.ParseInt(size, 10, 64)
		if ok && perr == nil && api.ValidCacheEntryName(name) {
			es = append(es, api.CacheEntry{Name: name, Size: n})
		}
	}
	return es, nil
}

func (h helperCaches) Install(ctx context.Context, c syncedCache, from string) error {
	args := []string{"cache-install", "--from", pathStage, "--to", h.syncDir(c), "--root", pathCacheVol}
	if h.uid != "" {
		args = append(args, "--uid", h.uid)
	}
	_, err := h.j.helper(ctx, h.mounts(c, from, true), args...)
	return err
}

func (h helperCaches) Export(ctx context.Context, c syncedCache, names []string, to string) error {
	if err := os.WriteFile(filepath.Join(to, ".names"), []byte(strings.Join(names, "\n")+"\n"), 0o666); err != nil {
		return err
	}
	_, err := h.j.helper(ctx, h.mounts(c, to, false), "cache-export", "--dir", h.syncDir(c), "--out", pathStage, "--names", pathStage+"/.names")
	return err
}
