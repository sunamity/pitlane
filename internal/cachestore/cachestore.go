// Package cachestore keeps the synced cache entries machines share (architecture §4, Caches).
// An entry is a file, stored at <dir>/<org>/<project>/<cache>/<name>. Names are content-addressed:
// an entry is created once and never rewritten, so an upload of a name the store has is a no-op.
// The time a file was last written or served is its last use, which orders eviction.
package cachestore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

var (
	ErrNotFound = errors.New("cache entry not found")
	ErrInvalid  = errors.New("invalid cache name")
	ErrTooLarge = errors.New("cache entry too large")
	ErrConflict = errors.New("cache entry name clashes with another entry")
)

// elem is what an org, project or cache name may be: one plain path element.
var elem = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Store is a directory of cache entries. It is safe for concurrent use.
type Store struct {
	dir string
	now func() time.Time

	mu   sync.Mutex
	used map[string]int64 // org -> bytes, once computed
}

// New returns a store in dir (created on first write). now is the clock (nil: the real one).
func New(dir string, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{dir: dir, now: now, used: map[string]int64{}}
}

// Dir is the directory the store keeps its files in.
func (s *Store) Dir() string { return s.dir }

func (s *Store) tmpDir() string { return filepath.Join(s.dir, ".tmp") }

// cacheDir is the directory of one project cache; the names are checked.
func (s *Store) cacheDir(org, project, cache string) (string, error) {
	for _, e := range []string{org, project, cache} {
		if !elem.MatchString(e) || e == "." || e == ".." {
			return "", fmt.Errorf("%w: %q", ErrInvalid, e)
		}
	}
	return filepath.Join(s.dir, org, project, cache), nil
}

// entryPath is the file of an entry; the names are checked and the result is under the cache dir.
func (s *Store) entryPath(org, project, cache, name string) (string, error) {
	dir, err := s.cacheDir(org, project, cache)
	if err != nil {
		return "", err
	}
	if !api.ValidCacheEntryName(name) {
		return "", fmt.Errorf("%w: %q", ErrInvalid, name)
	}
	p := filepath.Join(dir, filepath.FromSlash(name))
	if rel, err := filepath.Rel(dir, p); err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%w: %q", ErrInvalid, name)
	}
	return p, nil
}

// List is the entries of a cache, by name. A cache nobody uploaded to has none.
func (s *Store) List(org, project, cache string) ([]api.CacheEntry, error) {
	dir, err := s.cacheDir(org, project, cache)
	if err != nil {
		return nil, err
	}
	out := []api.CacheEntry{}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, api.CacheEntry{Name: filepath.ToSlash(rel), Size: fi.Size()})
		return nil
	})
	slices.SortFunc(out, func(a, b api.CacheEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// Open opens an entry for reading and marks it used. It returns ErrNotFound when there is none.
func (s *Store) Open(org, project, cache, name string) (*os.File, int64, error) {
	p, err := s.entryPath(org, project, cache, name)
	if err != nil {
		return nil, 0, err
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return nil, 0, ErrNotFound
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, ErrNotFound
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, ErrNotFound
	}
	now := s.now()
	os.Chtimes(p, now, now)
	return f, fi.Size(), nil
}

// Put stores an entry of at most max bytes (0: no bound) read from r, and reports whether it
// created it: one the store already has is left as it is (and counts as used), whatever r holds.
// The bytes go to a temporary file and are linked into place only once complete.
func (s *Store) Put(org, project, cache, name string, r io.Reader, max int64) (bool, error) {
	p, err := s.entryPath(org, project, cache, name)
	if err != nil {
		return false, err
	}
	if has, err := s.touchExisting(p); has || err != nil {
		if err == nil && r != nil {
			io.Copy(io.Discard, limit(r, max))
		}
		return false, err
	}
	if err := os.MkdirAll(s.tmpDir(), 0o750); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(s.tmpDir(), "entry-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, limit(r, max))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if max > 0 && n > max {
		return false, ErrTooLarge
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrExist) {
			return false, ErrConflict
		}
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A link never replaces: of two uploads of one name the first wins.
	if err := os.Link(tmp.Name(), p); err != nil {
		switch {
		case errors.Is(err, fs.ErrExist):
			if fi, serr := os.Lstat(p); serr == nil && fi.Mode().IsRegular() {
				return false, nil
			}
			return false, ErrConflict
		case errors.Is(err, syscall.ENOTDIR):
			return false, ErrConflict
		}
		return false, err
	}
	if _, ok := s.used[org]; ok {
		s.used[org] += n
	}
	return true, nil
}

// limit bounds r to max+1 bytes (so an excess is seen), or leaves it whole when max is 0.
func limit(r io.Reader, max int64) io.Reader {
	if max <= 0 {
		return r
	}
	return io.LimitReader(r, max+1)
}

// touchExisting marks an existing entry used. It reports whether p is one; a directory or other
// non-file at p is a conflict.
func (s *Store) touchExisting(p string) (bool, error) {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return false, nil
	case err != nil:
		return false, err
	case !fi.Mode().IsRegular():
		return false, ErrConflict
	}
	now := s.now()
	os.Chtimes(p, now, now)
	return true, nil
}

// Usage is the bytes the org's entries take.
func (s *Store) Usage(org string) (int64, error) {
	if !elem.MatchString(org) {
		return 0, fmt.Errorf("%w: %q", ErrInvalid, org)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n, ok := s.used[org]; ok {
		return n, nil
	}
	files, err := s.files(org)
	var n int64
	for _, f := range files {
		n += f.size
	}
	if err == nil {
		s.used[org] = n
	}
	return n, err
}

type file struct {
	path, key string // key: project/cache/name
	size      int64
	used      time.Time
}

// files are the org's entries (regular files below its directory).
func (s *Store) files(org string) ([]file, error) {
	root := filepath.Join(s.dir, org)
	var out []file
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, file{p, filepath.ToSlash(rel), fi.Size(), fi.ModTime()})
		return nil
	})
	return out, err
}

// Evict removes the org's least recently used entries until they take at most limit bytes (0: no
// cap), sparing the keys of keep (project/cache/name). It returns how many entries it removed.
func (s *Store) Evict(org string, limit int64, keep map[string]bool) (int, error) {
	if !elem.MatchString(org) {
		return 0, fmt.Errorf("%w: %q", ErrInvalid, org)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		return 0, nil
	}
	if n, ok := s.used[org]; ok && n <= limit {
		return 0, nil
	}
	files, err := s.files(org)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	slices.SortFunc(files, func(a, b file) int {
		if c := a.used.Compare(b.used); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})
	removed := 0
	for _, f := range files {
		if total <= limit {
			break
		}
		if keep[f.key] {
			continue
		}
		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		total -= f.size
		removed++
		s.pruneDirs(org, filepath.Dir(f.path))
	}
	s.used[org] = total
	return removed, nil
}

// pruneDirs removes dir and its parents while they are empty, never the org's directory.
func (s *Store) pruneDirs(org, dir string) {
	root := filepath.Join(s.dir, org)
	for dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)) {
		if os.Remove(dir) != nil { // not empty
			return
		}
		dir = filepath.Dir(dir)
	}
}

// Summaries lists the org's caches (of one project, or of all when project is empty) with their
// entries, bytes and last use, by project and cache.
func (s *Store) Summaries(org, project string) ([]api.CacheSummary, error) {
	if !elem.MatchString(org) {
		return nil, fmt.Errorf("%w: %q", ErrInvalid, org)
	}
	files, err := s.files(org)
	if err != nil {
		return nil, err
	}
	type id struct{ project, cache string }
	by := map[id]*api.CacheSummary{}
	for _, f := range files {
		parts := strings.SplitN(f.key, "/", 3)
		if len(parts) < 3 || (project != "" && parts[0] != project) {
			continue
		}
		k := id{parts[0], parts[1]}
		sm := by[k]
		if sm == nil {
			sm = &api.CacheSummary{Project: k.project, Cache: k.cache}
			by[k] = sm
		}
		sm.Entries++
		sm.Bytes += f.size
		if f.used.After(sm.LastUsed) {
			sm.LastUsed = f.used
		}
	}
	out := make([]api.CacheSummary, 0, len(by))
	for _, sm := range by {
		out = append(out, *sm)
	}
	slices.SortFunc(out, func(a, b api.CacheSummary) int {
		return strings.Compare(a.Project+"/"+a.Cache, b.Project+"/"+b.Cache)
	})
	return out, nil
}

// SweepTmp deletes unfinished uploads last written before cutoff (zero: all of them).
func (s *Store) SweepTmp(cutoff time.Time) {
	ents, _ := os.ReadDir(s.tmpDir())
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && (cutoff.IsZero() || fi.ModTime().Before(cutoff)) {
			os.Remove(filepath.Join(s.tmpDir(), e.Name()))
		}
	}
}
