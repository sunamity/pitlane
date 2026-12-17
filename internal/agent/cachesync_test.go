package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// fakeCacheServer is the server's machine.cache_* calls over memory, behind a real machineClient.
type fakeCacheServer struct {
	mu       sync.Mutex
	entries  map[string]string // name -> body
	gets     []string
	puts     []string
	failList bool
	failGet  map[string]bool // a get of these names answers 500
	short    map[string]bool // a get of these names ends early
	hang     bool            // a get never answers
	failPut  bool
	jobs     []string // "job/lease" of every call
	srv      *httptest.Server
	client   *machineClient
}

func newFakeCacheServer(t *testing.T, entries map[string]string) *fakeCacheServer {
	t.Helper()
	f := &fakeCacheServer{entries: entries, failGet: map[string]bool{}, short: map[string]bool{}}
	mux := http.NewServeMux()
	check := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		f.jobs = append(f.jobs, r.URL.Query().Get("job")+"/"+r.URL.Query().Get("lease"))
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" || r.PathValue("cache") != "turbo" {
			http.Error(w, "no", http.StatusForbidden)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /v1/caches/{cache}", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failList {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		var l api.CacheListing
		for name, body := range f.entries {
			l.Entries = append(l.Entries, api.CacheEntry{Name: name, Size: int64(len(body))})
		}
		slices.SortFunc(l.Entries, func(a, b api.CacheEntry) int { return strings.Compare(a.Name, b.Name) })
		writeJSONT(w, l)
	})
	mux.HandleFunc("GET /v1/caches/{cache}/entry", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r) {
			return
		}
		name := r.URL.Query().Get("name")
		f.mu.Lock()
		f.gets = append(f.gets, name)
		body, ok := f.entries[name]
		fail, short, hang := f.failGet[name], f.short[name], f.hang
		f.mu.Unlock()
		switch {
		case hang:
			<-r.Context().Done()
		case fail:
			http.Error(w, "boom", http.StatusInternalServerError)
		case !ok:
			http.Error(w, "none", http.StatusNotFound)
		case short:
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Write([]byte(body[:len(body)/2]))
		default:
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Write([]byte(body))
		}
	})
	mux.HandleFunc("PUT /v1/caches/{cache}/entry", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r) {
			return
		}
		name := r.URL.Query().Get("name")
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failPut {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		f.puts = append(f.puts, name)
		_, had := f.entries[name]
		if !had {
			f.entries[name] = string(b)
		}
		writeJSONT(w, api.CachePutResult{Created: !had})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.client = newMachineClient(f.srv.URL, "tok", "")
	return f
}

func writeJSONT(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// dirVolume is a cache volume's synced directory as a host directory.
type dirVolume struct {
	dir         string
	installs    int
	failList    bool
	failInstall bool
}

func (d *dirVolume) List(_ context.Context, _ syncedCache) ([]api.CacheEntry, error) {
	if d.failList {
		return nil, fmt.Errorf("docker is gone")
	}
	var out []api.CacheEntry
	filepath.WalkDir(d.dir, func(p string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			fi, _ := e.Info()
			rel, _ := filepath.Rel(d.dir, p)
			out = append(out, api.CacheEntry{Name: filepath.ToSlash(rel), Size: fi.Size()})
		}
		return nil
	})
	return out, nil
}

func (d *dirVolume) Install(_ context.Context, _ syncedCache, from string) error {
	if d.failInstall {
		return fmt.Errorf("install failed")
	}
	d.installs++
	return filepath.WalkDir(from, func(p string, e os.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if !api.ValidCacheEntryName(filepath.ToSlash(rel)) {
			return nil
		}
		dst := filepath.Join(d.dir, rel)
		if _, err := os.Lstat(dst); err == nil {
			return nil
		}
		os.MkdirAll(filepath.Dir(dst), 0o755)
		b, _ := os.ReadFile(p)
		return os.WriteFile(dst, b, 0o644)
	})
}

func (d *dirVolume) Export(_ context.Context, _ syncedCache, names []string, to string) error {
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(d.dir, n))
		if err != nil {
			continue
		}
		os.MkdirAll(filepath.Dir(filepath.Join(to, n)), 0o755)
		if err := os.WriteFile(filepath.Join(to, n), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (d *dirVolume) write(t *testing.T, name, body string) {
	t.Helper()
	p := filepath.Join(d.dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (d *dirVolume) read(name string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(d.dir, name))
	return string(b), err == nil
}

type syncRig struct {
	t    *testing.T
	srv  *fakeCacheServer
	vol  *dirVolume
	sync *cacheSync
	logs *[]string
}

func newSyncRig(t *testing.T, remote map[string]string) *syncRig {
	t.Helper()
	srv := newFakeCacheServer(t, remote)
	vol := &dirVolume{dir: t.TempDir()}
	var logs []string
	var mu sync.Mutex
	return &syncRig{t: t, srv: srv, vol: vol, logs: &logs, sync: &cacheSync{
		srv: srv.client, vol: vol, jobID: "j1", lease: "l1", stage: t.TempDir(),
		logf:        func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() },
		pullTimeout: 10 * time.Second, pullMax: 1 << 20, pushTimeout: 10 * time.Second, pushMax: 1 << 20,
	}}
}

func (r *syncRig) log() string { return strings.Join(*r.logs, "\n") }

var turbo = []syncedCache{{Name: "turbo", Volume: "v", Sync: "shared"}}

func TestSyncedCachesSelection(t *testing.T) {
	spec := api.JobSpec{Caches: map[string]api.Cache{
		"turbo": {Path: "/cache/turbo", Sync: "shared"},
		"deps":  {Path: "/root/.deps"},
		"tmp":   {Path: "/tmp/x", PerJob: true},
		"a":     {Path: "/a", Sync: "s/t"},
	}}
	got := syncedCaches(spec, func(n string) string { return "vol-" + n })
	if len(got) != 2 || got[0] != (syncedCache{"a", "vol-a", "s/t"}) || got[1] != (syncedCache{"turbo", "vol-turbo", "shared"}) {
		t.Fatalf("synced: %+v", got)
	}
	if syncedCaches(api.JobSpec{}, nil) != nil {
		t.Fatal("a job with no caches syncs none")
	}
}

func TestCachePullFetchesWhatIsMissing(t *testing.T) {
	r := newSyncRig(t, map[string]string{"a": "AAAA", "b": "server's b", "ab/cd/c": "CCCCC"})
	r.vol.write(t, "b", "mine") // present: kept as it is, not fetched again
	r.sync.Pull(context.Background(), turbo)

	if got, _ := r.vol.read("a"); got != "AAAA" {
		t.Errorf("a = %q", got)
	}
	if got, _ := r.vol.read("ab/cd/c"); got != "CCCCC" {
		t.Errorf("c = %q", got)
	}
	if got, _ := r.vol.read("b"); got != "mine" {
		t.Errorf("an entry the volume had was rewritten: %q", got)
	}
	slices.Sort(r.srv.gets)
	if strings.Join(r.srv.gets, ",") != "a,ab/cd/c" {
		t.Errorf("downloaded %v", r.srv.gets)
	}
	if !strings.Contains(r.log(), "cache turbo: pulled 2 entries (9 B) in ") && !strings.Contains(r.log(), "pulled 2 entries (9") {
		t.Errorf("log: %s", r.log())
	}
	if _, err := os.Stat(filepath.Join(r.sync.stage, "turbo", "in")); err == nil {
		t.Error("the staging directory stayed")
	}
	// Every call names the job and its lease.
	for _, j := range r.srv.jobs {
		if j != "j1/l1" {
			t.Errorf("call without the job's lease: %q", j)
		}
	}
}

func TestCachePullWithNothingToFetch(t *testing.T) {
	r := newSyncRig(t, map[string]string{"a": "A"})
	r.vol.write(t, "a", "A")
	r.sync.Pull(context.Background(), turbo)
	if r.vol.installs != 0 || len(r.srv.gets) != 0 || !strings.Contains(r.log(), "up to date") {
		t.Fatalf("installs %d gets %v log %s", r.vol.installs, r.srv.gets, r.log())
	}
}

func TestCachePullFailuresNeverStopTheJob(t *testing.T) {
	cases := map[string]func(r *syncRig){
		"list fails":    func(r *syncRig) { r.srv.failList = true },
		"volume fails":  func(r *syncRig) { r.vol.failList = true },
		"install fails": func(r *syncRig) { r.vol.failInstall = true },
		"server gone":   func(r *syncRig) { r.srv.srv.Close() },
		"wrong lease":   func(r *syncRig) { r.sync.srv = newMachineClient(r.srv.srv.URL, "bad-token", "") },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t, map[string]string{"a": "AAAA"})
			setup(r)
			done := make(chan struct{})
			go func() { r.sync.Pull(context.Background(), turbo); close(done) }()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("pull hangs")
			}
			if !strings.Contains(r.log(), "cache turbo:") {
				t.Errorf("nothing logged: %q", r.log())
			}
		})
	}
}

func TestCachePullKeepsWhatArrivedBeforeAFailure(t *testing.T) {
	r := newSyncRig(t, map[string]string{"a": "AAAA", "b": "BBBB", "c": "CCCC"})
	r.srv.failGet["b"] = true
	r.sync.Pull(context.Background(), turbo)
	if got, _ := r.vol.read("a"); got != "AAAA" {
		t.Errorf("a = %q: what arrived was dropped", got)
	}
	if _, ok := r.vol.read("b"); ok {
		t.Error("b arrived")
	}
	if !strings.Contains(r.log(), "runs colder") || !strings.Contains(r.log(), "pulled 1 entries") {
		t.Errorf("log: %s", r.log())
	}
}

func TestCachePullDropsAShortDownload(t *testing.T) {
	r := newSyncRig(t, map[string]string{"a": "AAAAAAAA"})
	r.srv.short["a"] = true
	r.sync.Pull(context.Background(), turbo)
	if _, ok := r.vol.read("a"); ok {
		t.Fatal("a partial entry was installed")
	}
}

func TestCachePullSkipsUnsafeNames(t *testing.T) {
	r := newSyncRig(t, map[string]string{"../escape": "x", "/abs": "x", ".hidden": "x", "ok": "fine"})
	// The listing is the server's word, but a name the agent would not accept is never fetched.
	r.sync.Pull(context.Background(), turbo)
	if got, _ := r.vol.read("ok"); got != "fine" {
		t.Errorf("ok = %q", got)
	}
	if slices.Contains(r.srv.gets, "../escape") || slices.Contains(r.srv.gets, "/abs") || slices.Contains(r.srv.gets, ".hidden") {
		t.Errorf("fetched an unsafe name: %v", r.srv.gets)
	}
	if _, err := os.Stat(filepath.Join(r.sync.stage, "escape")); err == nil {
		t.Error("a file escaped the staging directory")
	}
}

func TestCachePullBounds(t *testing.T) {
	// Size: entries that do not fit in what is left are skipped, smaller ones still come.
	r := newSyncRig(t, map[string]string{"a": strings.Repeat("a", 600), "b": strings.Repeat("b", 600), "c": "cc"})
	r.sync.pullMax = 700
	r.sync.Pull(context.Background(), turbo)
	if _, ok := r.vol.read("a"); !ok {
		t.Error("a fits and was not pulled")
	}
	if _, ok := r.vol.read("b"); ok {
		t.Error("b went past the size bound")
	}
	if _, ok := r.vol.read("c"); !ok {
		t.Error("c fits and was not pulled")
	}

	// Time: a download that never ends is cut off, and the pull returns on time.
	r2 := newSyncRig(t, map[string]string{"a": "A"})
	r2.srv.hang = true
	r2.sync.pullTimeout = 300 * time.Millisecond
	start := time.Now()
	r2.sync.Pull(context.Background(), turbo)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("pull took %s past its bound", d)
	}
	if !strings.Contains(r2.log(), "runs colder") {
		t.Errorf("log: %s", r2.log())
	}
}

func TestCachePullStopsWithTheJobContext(t *testing.T) {
	r := newSyncRig(t, map[string]string{"a": "A"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.sync.Pull(ctx, turbo) // must return, not panic
	if _, ok := r.vol.read("a"); ok {
		t.Error("pulled after the job was cancelled")
	}
}

func TestCachePushUploadsWhatTheServerLacks(t *testing.T) {
	r := newSyncRig(t, map[string]string{"b": "already there"})
	r.vol.write(t, "a", "AAA")
	r.vol.write(t, "b", "BBB")
	r.vol.write(t, "x/y/c", "CC")
	r.sync.Push(context.Background(), turbo)

	slices.Sort(r.srv.puts)
	if strings.Join(r.srv.puts, ",") != "a,x/y/c" {
		t.Fatalf("uploaded %v", r.srv.puts)
	}
	if r.srv.entries["a"] != "AAA" || r.srv.entries["x/y/c"] != "CC" || r.srv.entries["b"] != "already there" {
		t.Fatalf("server: %v", r.srv.entries)
	}
	if !strings.Contains(r.log(), "pushed 2 new entries (5") {
		t.Errorf("log: %s", r.log())
	}
	if _, err := os.Stat(filepath.Join(r.sync.stage, "turbo", "out")); err == nil {
		t.Error("the staging directory stayed")
	}
	// Run again: nothing new.
	r.srv.puts = nil
	r.sync.Push(context.Background(), turbo)
	if len(r.srv.puts) != 0 || !strings.Contains(r.log(), "nothing new to push") {
		t.Errorf("second push: %v %s", r.srv.puts, r.log())
	}
}

func TestCachePushBoundsAndFailures(t *testing.T) {
	r := newSyncRig(t, map[string]string{})
	r.vol.write(t, "small", "s")
	r.vol.write(t, "big", strings.Repeat("b", 2000))
	r.sync.pushMax = 1000
	r.sync.Push(context.Background(), turbo)
	if _, ok := r.srv.entries["big"]; ok {
		t.Error("an entry over the size bound was pushed")
	}
	if _, ok := r.srv.entries["small"]; !ok {
		t.Error("small was not pushed")
	}

	for name, setup := range map[string]func(r *syncRig){
		"upload fails": func(r *syncRig) { r.srv.failPut = true },
		"list fails":   func(r *syncRig) { r.srv.failList = true },
		"volume fails": func(r *syncRig) { r.vol.failList = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t, map[string]string{})
			r.vol.write(t, "a", "A")
			setup(r)
			r.sync.Push(context.Background(), turbo) // logs, never panics or hangs
			if !strings.Contains(r.log(), "cache turbo:") {
				t.Errorf("nothing logged: %q", r.log())
			}
		})
	}
}

// Only a passed job pushes: the entries of failed, cancelled, errored and stopped jobs stay.
func TestCachesArePushedOnlyAfterAPass(t *testing.T) {
	for state, want := range map[string]bool{
		api.StatePassed: true, api.StateFailed: false, api.StateCancelled: false,
		api.StateError: false, api.StateOOM: false, api.StatePreempted: false,
	} {
		r := newSyncRig(t, map[string]string{})
		r.vol.write(t, "a", "A")
		j := &job{sync: r.sync, synced: turbo}
		j.pushCaches(context.Background(), &api.Report{State: state})
		if _, pushed := r.srv.entries["a"]; pushed != want {
			t.Errorf("state %s: pushed=%v, want %v", state, pushed, want)
		}
	}
	// A passed job whose context ended (cancelled while finishing) pushes nothing either.
	r := newSyncRig(t, map[string]string{})
	r.vol.write(t, "a", "A")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errCancelled)
	(&job{sync: r.sync, synced: turbo}).pushCaches(ctx, &api.Report{State: api.StatePassed})
	if len(r.srv.entries) != 0 {
		t.Error("pushed after a cancel")
	}
	// A job with no synced cache has no sync at all.
	(&job{}).pushCaches(context.Background(), &api.Report{State: api.StatePassed})
}
