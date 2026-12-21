// Package snapstore keeps the projects' snapshot caches on the server (architecture §4,
// Snapshots). An entry is an opaque tar file, named by the key its project computed, per org,
// project and container platform:
//
//	<dir>/<org>/<project>/<platform slug>/<key>.tar   the bytes, never rewritten
//	<dir>/<org>/<project>/<platform slug>/<key>.json  api.SnapshotEntry (digest, size, time, producer)
//
// A trusted producer's upload is a candidate first, kept apart per job:
//
//	<dir>/.pending/<org>/<project>/<job>/<platform slug>/<key>.tar (+ .json)
//
// and becomes an entry only when the server publishes the job's candidates (its job, and the
// job's group, passed): each moves into place by rename, and a key already published stays as
// it is. The digest of the bytes is computed while they are received; machines check it on every
// download, so a corrupt entry is a cache miss.
package snapstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

var (
	ErrNotFound = errors.New("snapshot entry not found")
	ErrInvalid  = errors.New("invalid snapshot name")
	ErrTooLarge = errors.New("snapshot entry too large")
	ErrDigest   = errors.New("snapshot entry digest mismatch")
)

// elem is what an org, project or job name may be: one plain path element.
var elem = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

const pendingDir = ".pending"

// Store is a directory of snapshot entries. It is safe for concurrent use.
type Store struct {
	dir string
	now func() time.Time
	mu  sync.Mutex // publishing, retention and deletion
}

// New returns a store in dir (created on first write). now is the clock (nil: the real one).
func New(dir string, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{dir: dir, now: now}
}

// Dir is the directory the store keeps its files in.
func (s *Store) Dir() string { return s.dir }

func (s *Store) tmpDir() string { return filepath.Join(s.dir, ".tmp") }

func check(parts ...string) error {
	for _, e := range parts {
		if !elem.MatchString(e) {
			return fmt.Errorf("%w: %q", ErrInvalid, e)
		}
	}
	return nil
}

func slugOf(platform string) (string, error) {
	if api.PlatformOf(api.PlatformSlug(platform)) == "" {
		return "", fmt.Errorf("%w: platform %q", ErrInvalid, platform)
	}
	return api.PlatformSlug(platform), nil
}

// platformDir is the directory of a project's entries for one platform.
func (s *Store) platformDir(org, project, platform string) (string, error) {
	if err := check(org, project); err != nil {
		return "", err
	}
	slug, err := slugOf(platform)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.dir, org, project, slug), nil
}

func (s *Store) pendingJobDir(org, project, job string) (string, error) {
	if err := check(org, project, job); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, pendingDir, org, project, job), nil
}

func readMeta(path string) (api.SnapshotEntry, error) {
	var e api.SnapshotEntry
	b, err := os.ReadFile(path)
	if err != nil {
		return e, err
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, err
	}
	if !api.ValidSnapshotKey(e.Key) || len(e.SHA256) != 64 {
		return e, fmt.Errorf("%s: incomplete entry metadata", filepath.Base(path))
	}
	return e, nil
}

// entries reads the entries of one directory: a .tar with its .json, whose size matches.
// Anything else (a half-published pair, a stray file) is left out.
func entries(dir string) ([]api.SnapshotEntry, error) {
	des, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []api.SnapshotEntry
	for _, de := range des {
		key := api.SnapshotKeyOf(de.Name())
		if key == "" || !de.Type().IsRegular() {
			continue
		}
		e, err := readMeta(filepath.Join(dir, key+".json"))
		if err != nil || e.Key != key {
			continue
		}
		fi, err := de.Info()
		if err != nil || fi.Size() != e.Size {
			continue
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b api.SnapshotEntry) int {
		if c := b.Published.Compare(a.Published); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out, nil
}

// List is the published entries of a project for one platform, newest first.
func (s *Store) List(org, project, platform string) ([]api.SnapshotEntry, error) {
	dir, err := s.platformDir(org, project, platform)
	if err != nil {
		return nil, err
	}
	return entries(dir)
}

// Open opens a published entry for reading. It returns ErrNotFound when there is none.
func (s *Store) Open(org, project, platform, key string) (*os.File, api.SnapshotEntry, error) {
	dir, err := s.platformDir(org, project, platform)
	if err != nil {
		return nil, api.SnapshotEntry{}, err
	}
	if !api.ValidSnapshotKey(key) {
		return nil, api.SnapshotEntry{}, fmt.Errorf("%w: key %q", ErrInvalid, key)
	}
	e, err := readMeta(filepath.Join(dir, key+".json"))
	if err != nil || e.Key != key {
		return nil, e, ErrNotFound
	}
	p := filepath.Join(dir, api.SnapshotFile(key))
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() != e.Size {
		return nil, e, ErrNotFound
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, e, ErrNotFound
	}
	return f, e, nil
}

// Has reports whether a key is published for the platform.
func (s *Store) Has(org, project, platform, key string) bool {
	f, _, err := s.Open(org, project, platform, key)
	if err == nil {
		f.Close()
	}
	return err == nil
}

// Candidate is what a trusted producer uploaded for one key.
type Candidate struct {
	Org, Project, Job, Platform, Key string
	Commit                           string
	Attempt                          int
}

// PutPending stores a candidate of at most max bytes read from r, whose SHA-256 must be sha
// (when given). A later upload of the same job, platform and key replaces it. The bytes go to a
// temporary file and are renamed into place only once complete and checked.
func (s *Store) PutPending(c Candidate, r io.Reader, max int64, sha string) (api.SnapshotEntry, error) {
	jobDir, err := s.pendingJobDir(c.Org, c.Project, c.Job)
	if err != nil {
		return api.SnapshotEntry{}, err
	}
	slug, err := slugOf(c.Platform)
	if err != nil {
		return api.SnapshotEntry{}, err
	}
	if !api.ValidSnapshotKey(c.Key) {
		return api.SnapshotEntry{}, fmt.Errorf("%w: key %q", ErrInvalid, c.Key)
	}
	if err := os.MkdirAll(s.tmpDir(), 0o700); err != nil {
		return api.SnapshotEntry{}, err
	}
	tmp, err := os.CreateTemp(s.tmpDir(), "snapshot-*")
	if err != nil {
		return api.SnapshotEntry{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	src := r
	if max > 0 {
		src = io.LimitReader(r, max+1)
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return api.SnapshotEntry{}, err
	}
	if max > 0 && n > max {
		return api.SnapshotEntry{}, ErrTooLarge
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sha != "" && sum != sha {
		return api.SnapshotEntry{}, ErrDigest
	}
	e := api.SnapshotEntry{Key: c.Key, Platform: c.Platform, Size: n, SHA256: sum, Job: c.Job, Commit: c.Commit}
	dir := filepath.Join(jobDir, slug)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return e, err
	}
	meta, _ := json.Marshal(pendingMeta{SnapshotEntry: e, Attempt: c.Attempt})
	if err := writeFile(filepath.Join(dir, c.Key+".json"), meta); err != nil {
		return e, err
	}
	os.Chmod(tmp.Name(), 0o400)
	return e, os.Rename(tmp.Name(), filepath.Join(dir, api.SnapshotFile(c.Key)))
}

// pendingMeta is a candidate's metadata: the entry plus the attempt that uploaded it.
type pendingMeta struct {
	api.SnapshotEntry
	Attempt int `json:"attempt"`
}

// writeFile writes b to path through a temporary file and a rename.
func writeFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PendingJob is a job with candidates waiting.
type PendingJob struct {
	Org, Project, Job string
	Since             time.Time // when its directory was last written
}

// Pending lists the jobs with candidates.
func (s *Store) Pending() ([]PendingJob, error) {
	var out []PendingJob
	root := filepath.Join(s.dir, pendingDir)
	orgs, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, o := range orgs {
		projects, _ := os.ReadDir(filepath.Join(root, o.Name()))
		for _, p := range projects {
			jobs, _ := os.ReadDir(filepath.Join(root, o.Name(), p.Name()))
			for _, j := range jobs {
				fi, err := j.Info()
				if err != nil || !j.IsDir() {
					continue
				}
				out = append(out, PendingJob{Org: o.Name(), Project: p.Name(), Job: j.Name(), Since: fi.ModTime()})
			}
		}
	}
	return out, nil
}

// HasPending reports whether a job has candidates.
func (s *Store) HasPending(org, project, job string) bool {
	dir, err := s.pendingJobDir(org, project, job)
	if err != nil {
		return false
	}
	_, err = os.Stat(dir)
	return err == nil
}

// Publish makes a job's candidates from attempt (0: any attempt) entries, each by rename,
// unless their key is published already, and removes the job's candidates. It returns the
// entries it published.
func (s *Store) Publish(org, project, job string, attempt int) ([]api.SnapshotEntry, error) {
	jobDir, err := s.pendingJobDir(org, project, job)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.removePending(org, project, jobDir)
	slugs, err := os.ReadDir(jobDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []api.SnapshotEntry
	for _, sd := range slugs {
		platform := api.PlatformOf(sd.Name())
		if platform == "" || !sd.IsDir() {
			continue
		}
		src := filepath.Join(jobDir, sd.Name())
		dst := filepath.Join(s.dir, org, project, sd.Name())
		des, _ := os.ReadDir(src)
		for _, de := range des {
			key := api.SnapshotKeyOf(de.Name())
			if key == "" || !de.Type().IsRegular() {
				continue
			}
			var m pendingMeta
			b, err := os.ReadFile(filepath.Join(src, key+".json"))
			if err != nil || json.Unmarshal(b, &m) != nil || m.Key != key || (attempt > 0 && m.Attempt != attempt) {
				continue
			}
			if fi, err := de.Info(); err != nil || fi.Size() != m.Size {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dst, api.SnapshotFile(key))); err == nil {
				continue // the first publish of a key wins
			}
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return out, err
			}
			e := m.SnapshotEntry
			e.Platform, e.Published = platform, s.now().UTC()
			meta, _ := json.Marshal(e)
			// The bytes first: an entry counts only once its metadata is there too.
			if err := os.Rename(filepath.Join(src, de.Name()), filepath.Join(dst, api.SnapshotFile(key))); err != nil {
				return out, err
			}
			if err := writeFile(filepath.Join(dst, key+".json"), meta); err != nil {
				os.Remove(filepath.Join(dst, api.SnapshotFile(key)))
				return out, err
			}
			out = append(out, e)
		}
	}
	return out, nil
}

// Discard removes a job's candidates.
func (s *Store) Discard(org, project, job string) error {
	jobDir, err := s.pendingJobDir(org, project, job)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removePending(org, project, jobDir)
	return nil
}

func (s *Store) removePending(org, project, jobDir string) {
	os.RemoveAll(jobDir)
	os.Remove(filepath.Join(s.dir, pendingDir, org, project))
	os.Remove(filepath.Join(s.dir, pendingDir, org))
}

// Retain keeps, of each platform's entries of a project, the keep newest published within ttl,
// and removes the rest. It returns how many it removed.
func (s *Store) Retain(org, project string, keep int, ttl time.Duration) (int, error) {
	if err := check(org, project); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-ttl)
	removed := 0
	for _, platform := range api.ImagePlatforms {
		dir := filepath.Join(s.dir, org, project, api.PlatformSlug(platform))
		es, err := entries(dir)
		if err != nil {
			return removed, err
		}
		valid := map[string]bool{}
		for i, e := range es {
			if i < keep && e.Published.After(cutoff) {
				valid[e.Key] = true
			}
		}
		des, _ := os.ReadDir(dir)
		for _, de := range des {
			name := de.Name()
			key := api.SnapshotKeyOf(name)
			if key == "" {
				key, _ = strings.CutSuffix(name, ".json")
			}
			if valid[key] {
				continue
			}
			if os.RemoveAll(filepath.Join(dir, name)) == nil && strings.HasSuffix(name, ".tar") {
				removed++
			}
		}
		os.Remove(dir)
	}
	os.Remove(filepath.Join(s.dir, org, project))
	return removed, nil
}

// Projects lists the projects of an org that have entries.
func (s *Store) Projects(org string) ([]string, error) {
	if err := check(org); err != nil {
		return nil, err
	}
	des, err := os.ReadDir(filepath.Join(s.dir, org))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && elem.MatchString(de.Name()) {
			out = append(out, de.Name())
		}
	}
	return out, err
}

// Delete removes published entries: one key, every key of one platform (key ""), or the whole
// project (platform ""). It returns how many entries it removed.
func (s *Store) Delete(org, project, platform, key string) (int, error) {
	if err := check(org, project); err != nil {
		return 0, err
	}
	if key != "" && !api.ValidSnapshotKey(key) {
		return 0, fmt.Errorf("%w: key %q", ErrInvalid, key)
	}
	platforms := api.ImagePlatforms
	if platform != "" {
		if _, err := slugOf(platform); err != nil {
			return 0, err
		}
		platforms = []string{platform}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for _, p := range platforms {
		dir := filepath.Join(s.dir, org, project, api.PlatformSlug(p))
		es, err := entries(dir)
		if err != nil {
			return removed, err
		}
		for _, e := range es {
			if key != "" && e.Key != key {
				continue
			}
			os.Remove(filepath.Join(dir, e.Key+".json"))
			os.Remove(filepath.Join(dir, api.SnapshotFile(e.Key)))
			removed++
		}
		os.Remove(dir)
	}
	os.Remove(filepath.Join(s.dir, org, project))
	return removed, nil
}

// Summaries lists the snapshot caches of an org (of one project, or all when project is ""), per
// project and platform, with the entries newest first and the count of jobs with candidates.
func (s *Store) Summaries(org, project string) ([]api.SnapshotSummary, error) {
	projects, err := s.Projects(org)
	if err != nil {
		return nil, err
	}
	pending := map[string]int{}
	if pj, err := s.Pending(); err == nil {
		for _, p := range pj {
			if p.Org == org {
				pending[p.Project]++
			}
		}
	}
	for p := range pending {
		if !slices.Contains(projects, p) {
			projects = append(projects, p)
		}
	}
	slices.Sort(projects)
	out := []api.SnapshotSummary{}
	for _, p := range projects {
		if project != "" && p != project {
			continue
		}
		listed := false
		for _, platform := range api.ImagePlatforms {
			es, err := s.List(org, p, platform)
			if err != nil {
				return nil, err
			}
			if len(es) == 0 {
				continue
			}
			sm := api.SnapshotSummary{Project: p, Platform: platform, Entries: es, Pending: pending[p]}
			for _, e := range es {
				sm.Bytes += e.Size
			}
			out = append(out, sm)
			listed = true
		}
		if !listed && pending[p] > 0 {
			out = append(out, api.SnapshotSummary{Project: p, Entries: []api.SnapshotEntry{}, Pending: pending[p]})
		}
	}
	return out, nil
}

// Usage is the bytes the store takes (entries, candidates and unfinished uploads).
func (s *Store) Usage() (int64, error) {
	var n int64
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n, err
}

// SweepTmp deletes unfinished uploads last written before cutoff (zero: all of them).
func (s *Store) SweepTmp(cutoff time.Time) {
	des, _ := os.ReadDir(s.tmpDir())
	for _, de := range des {
		if fi, err := de.Info(); err == nil && fi.Mode().IsRegular() && (cutoff.IsZero() || fi.ModTime().Before(cutoff)) {
			os.Remove(filepath.Join(s.tmpDir(), de.Name()))
		}
	}
}
