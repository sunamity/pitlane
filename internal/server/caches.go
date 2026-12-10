package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cachestore"
	"github.com/sunamity/pitlane/internal/store"
)

// Synced caches (architecture §4, Caches). The server keeps the entries machines pushed after a
// passed job, per org, project and cache, under caches/ in the data dir (cachestore), and serves
// them to machines starting a job of the project. A machine reaches only the synced caches of
// the project of a job it holds the lease of, as with images.

// cacheRequest is a machine's request about one synced cache of a job it holds.
type cacheRequest struct {
	org, project, cache string
}

// cacheRequest checks the lease and that the leased job's spec declares the cache with sync.
func (s *Server) cacheRequest(c *call) (cacheRequest, error) {
	q := c.r.URL.Query()
	r := cacheRequest{org: c.org(), cache: c.r.PathValue("cache")}
	j, err := s.store.LeasedJob(c.r.Context(), r.org, c.p.Machine, q.Get("job"), q.Get("lease"))
	if err != nil {
		return r, err
	}
	r.project = j.Project
	if def, ok := j.Spec.Caches[r.cache]; !ok || def.Sync == "" || def.PerJob {
		return r, api.E(api.CodeNotFound, "declare the cache with sync in the project's spec", "job %s has no synced cache %q", j.ID, r.cache)
	}
	return r, nil
}

// cacheName is the entry name of the request, checked.
func cacheName(c *call) (string, error) {
	name := c.r.URL.Query().Get("name")
	if !api.ValidCacheEntryName(name) {
		return "", api.E(api.CodeBadRequest, "", "entry name %q: want a plain relative path of at most %d segments without dots at the start", name, api.MaxCacheDepth)
	}
	return name, nil
}

func cacheError(err error) error {
	switch {
	case errors.Is(err, cachestore.ErrInvalid):
		return api.E(api.CodeBadRequest, "", "%v", err)
	case errors.Is(err, cachestore.ErrNotFound):
		return api.E(api.CodeNotFound, "machine.cache_list", "no such cache entry")
	case errors.Is(err, cachestore.ErrConflict):
		return api.E(api.CodeConflict, "", "the entry's name clashes with another entry (a file where a directory is needed, or the reverse)")
	}
	return err
}

func (s *Server) machineCacheList(c *call) (any, error) {
	r, err := s.cacheRequest(c)
	if err != nil {
		return nil, err
	}
	es, err := s.caches.List(r.org, r.project, r.cache)
	if err != nil {
		return nil, cacheError(err)
	}
	return api.CacheListing{Entries: es}, nil
}

func (s *Server) machineCacheGet(c *call) (any, error) {
	r, err := s.cacheRequest(c)
	if err != nil {
		return nil, err
	}
	name, err := cacheName(c)
	if err != nil {
		return nil, err
	}
	f, size, err := s.caches.Open(r.org, r.project, r.cache, name)
	if err != nil {
		return nil, cacheError(err)
	}
	defer f.Close()
	h := c.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, f) // a short body is seen by the machine, which drops the file
	return written, nil
}

func (s *Server) machineCachePut(c *call) (any, error) {
	r, err := s.cacheRequest(c)
	if err != nil {
		return nil, err
	}
	name, err := cacheName(c)
	if err != nil {
		return nil, err
	}
	ctx := c.r.Context()
	st, err := s.store.Settings(ctx, r.org)
	if err != nil {
		return nil, err
	}
	_, limit := store.CacheSyncLimits(st)
	tooLarge := api.E(api.CodeTooLarge, "keep the synced files small, or raise cache_entry_max (settings.put)",
		"cache entry %s is larger than cache_entry_max (%s)", name, api.FormatSize(limit))
	if c.r.ContentLength > limit {
		return nil, tooLarge
	}
	created, err := s.caches.Put(r.org, r.project, r.cache, name, http.MaxBytesReader(c.w, c.r.Body, limit), limit)
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, cachestore.ErrTooLarge), errors.As(err, &maxErr):
		return nil, tooLarge
	case err != nil:
		return nil, cacheError(err)
	}
	if created {
		s.log.Info("cache entry stored", "project", r.project, "cache", r.cache, "name", name, "machine", c.p.Machine)
		s.enforceCacheQuota(r.org, st, map[string]bool{r.project + "/" + r.cache + "/" + name: true})
	}
	return api.CachePutResult{Created: created}, nil
}

func (s *Server) cachesList(c *call) (any, error) {
	return s.caches.Summaries(c.org(), c.r.URL.Query().Get("project"))
}

// enforceCacheQuota keeps the synced entries within cache_sync_max, least recently used first,
// sparing keep (an entry just stored).
func (s *Server) enforceCacheQuota(org string, st api.Settings, keep map[string]bool) {
	limit, _ := store.CacheSyncLimits(st)
	if limit == 0 {
		return
	}
	n, err := s.caches.Evict(org, limit, keep)
	if err != nil {
		s.log.Error("caches: quota", "err", err)
	}
	if n > 0 {
		s.log.Info("caches: over cache_sync_max, removed the least recently used", "entries", n, "limit", api.FormatSize(limit))
	}
}

// cachesCheck reports the disk the synced cache entries take.
func (s *Server) cachesCheck(ctx context.Context, org string) api.Check {
	used, err := s.caches.Usage(org)
	if err != nil {
		return api.Check{Name: "caches", OK: false, Detail: err.Error(), Next: "check " + s.caches.Dir()}
	}
	st, _ := s.store.Settings(ctx, org)
	total, _ := store.CacheSyncLimits(st)
	limit := "no cap"
	if total > 0 {
		limit = "cache_sync_max " + api.FormatSize(total)
	}
	return api.Check{Name: "caches", OK: true, Detail: "synced caches take " + api.FormatSize(used) + " in " + s.caches.Dir() + " (" + limit + ")"}
}
