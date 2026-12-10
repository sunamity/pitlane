package cachestore

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, s *Store, name, body string) bool {
	t.Helper()
	created, err := s.Put("default", "app", "turbo", name, strings.NewReader(body), 0)
	if err != nil {
		t.Fatalf("put %s: %v", name, err)
	}
	return created
}

func TestPutListOpen(t *testing.T) {
	s := New(t.TempDir(), nil)
	if es, err := s.List("default", "app", "turbo"); err != nil || len(es) != 0 {
		t.Fatalf("empty: %v %v", es, err)
	}
	if !put(t, s, "aaa.tar.zst", "hello") || !put(t, s, "ab/cd/x", "nested") {
		t.Fatal("a new entry must be created")
	}
	es, err := s.List("default", "app", "turbo")
	if err != nil || len(es) != 2 || es[0].Name != "aaa.tar.zst" || es[0].Size != 5 || es[1].Name != "ab/cd/x" || es[1].Size != 6 {
		t.Fatalf("list: %+v %v", es, err)
	}
	f, size, err := s.Open("default", "app", "turbo", "ab/cd/x")
	if err != nil || size != 6 {
		t.Fatalf("open: %v %d", err, size)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "nested" {
		t.Fatalf("body %q", b)
	}
	if _, _, err := s.Open("default", "app", "turbo", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entry: %v", err)
	}
	// Caches of other projects and names are separate.
	if es, _ := s.List("default", "other", "turbo"); len(es) != 0 {
		t.Fatalf("another project sees %v", es)
	}
	if es, _ := s.List("default", "app", "other"); len(es) != 0 {
		t.Fatalf("another cache sees %v", es)
	}
}

func TestPutIsIdempotentAndNeverRewrites(t *testing.T) {
	s := New(t.TempDir(), nil)
	put(t, s, "h1", "first")
	if put(t, s, "h1", "second, different bytes") {
		t.Fatal("a second upload of a name created it again")
	}
	f, _, _ := s.Open("default", "app", "turbo", "h1")
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "first" {
		t.Fatalf("an entry was rewritten: %q", b)
	}
	if u, _ := s.Usage("default"); u != 5 {
		t.Fatalf("usage %d", u)
	}
}

func TestNamesAreChecked(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "caches"), nil)
	for _, name := range []string{"../escape", "a/../../escape", "/etc/passwd", ".hidden", "a//b", "", "..", "a/b/c/d/e"} {
		if _, err := s.Put("default", "app", "turbo", name, strings.NewReader("x"), 0); !errors.Is(err, ErrInvalid) {
			t.Errorf("put %q: %v", name, err)
		}
		if _, _, err := s.Open("default", "app", "turbo", name); !errors.Is(err, ErrInvalid) {
			t.Errorf("open %q: %v", name, err)
		}
	}
	for _, bad := range [][3]string{{"..", "app", "c"}, {"default", "../x", "c"}, {"default", "app", ".."}, {"default", "a/b", "c"}, {"", "app", "c"}} {
		if _, err := s.List(bad[0], bad[1], bad[2]); !errors.Is(err, ErrInvalid) {
			t.Errorf("list %v: %v", bad, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "escape")); err == nil {
		t.Fatal("a file was written outside the store")
	}
}

func TestSymlinksAreNotEntries(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "caches"), nil)
	put(t, s, "real", "data")
	secret := filepath.Join(dir, "secret")
	os.WriteFile(secret, []byte("s3cret"), 0o600)
	base := filepath.Join(dir, "caches", "default", "app", "turbo")
	if err := os.Symlink(secret, filepath.Join(base, "link")); err != nil {
		t.Skip("no symlinks")
	}
	if es, _ := s.List("default", "app", "turbo"); len(es) != 1 || es[0].Name != "real" {
		t.Fatalf("a link is listed: %+v", es)
	}
	if _, _, err := s.Open("default", "app", "turbo", "link"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a link was served: %v", err)
	}
	if _, err := s.Put("default", "app", "turbo", "link", strings.NewReader("x"), 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a link was written through: %v", err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "s3cret" {
		t.Fatal("the file behind a link was changed")
	}
}

func TestNameClashes(t *testing.T) {
	s := New(t.TempDir(), nil)
	put(t, s, "a", "file")
	if _, err := s.Put("default", "app", "turbo", "a/b", strings.NewReader("x"), 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a directory where a file is: %v", err)
	}
	put(t, s, "d/x", "x")
	if _, err := s.Put("default", "app", "turbo", "d", strings.NewReader("x"), 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a file where a directory is: %v", err)
	}
}

func TestPutBound(t *testing.T) {
	s := New(t.TempDir(), nil)
	if _, err := s.Put("default", "app", "turbo", "big", bytes.NewReader(make([]byte, 11)), 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the bound: %v", err)
	}
	if es, _ := s.List("default", "app", "turbo"); len(es) != 0 {
		t.Fatalf("a refused upload left %v", es)
	}
	if created, err := s.Put("default", "app", "turbo", "ok", bytes.NewReader(make([]byte, 10)), 10); err != nil || !created {
		t.Fatalf("at the bound: %v %v", created, err)
	}
	if ents, _ := os.ReadDir(s.tmpDir()); len(ents) != 0 {
		t.Fatalf("temporary files left: %v", ents)
	}
}

type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, errors.New("connection reset")
	}
	f.n--
	return copy(p, "abc"), nil
}

func TestBrokenUploadLeavesNothing(t *testing.T) {
	s := New(t.TempDir(), nil)
	if _, err := s.Put("default", "app", "turbo", "half", &failingReader{n: 3}, 0); err == nil {
		t.Fatal("a broken upload was accepted")
	}
	if es, _ := s.List("default", "app", "turbo"); len(es) != 0 {
		t.Fatalf("a partial entry is visible: %v", es)
	}
}

func age(t *testing.T, s *Store, project, cache, name string, ago time.Duration) {
	t.Helper()
	p := filepath.Join(s.dir, "default", project, cache, filepath.FromSlash(name))
	at := time.Now().Add(-ago)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestEvictLeastRecentlyUsed(t *testing.T) {
	s := New(t.TempDir(), nil)
	for _, n := range []string{"a", "b", "c", "d"} {
		put(t, s, n, strings.Repeat(n, 100))
	}
	age(t, s, "app", "turbo", "a", 4*time.Hour)
	age(t, s, "app", "turbo", "b", 3*time.Hour)
	age(t, s, "app", "turbo", "c", 2*time.Hour)
	age(t, s, "app", "turbo", "d", time.Hour)

	// Serving an entry uses it: a is now the newest.
	f, _, _ := s.Open("default", "app", "turbo", "a")
	f.Close()

	if n, err := s.Evict("default", 250, map[string]bool{"app/turbo/b": true}); err != nil || n != 2 {
		t.Fatalf("evict: %d %v", n, err)
	}
	es, _ := s.List("default", "app", "turbo")
	var names []string
	for _, e := range es {
		names = append(names, e.Name)
	}
	// c and d were the least recently used after a was served; b is spared.
	if strings.Join(names, ",") != "a,b" {
		t.Fatalf("kept %v, want a,b", names)
	}
	if u, _ := s.Usage("default"); u != 200 {
		t.Fatalf("usage %d", u)
	}
	// No cap, or under the cap: nothing goes.
	if n, _ := s.Evict("default", 0, nil); n != 0 {
		t.Fatal("no cap evicted")
	}
	if n, _ := s.Evict("default", 1000, nil); n != 0 {
		t.Fatal("under the cap evicted")
	}
}

func TestEvictPrunesEmptyDirectories(t *testing.T) {
	s := New(t.TempDir(), nil)
	put(t, s, "ab/cd/x", "xxxx")
	if _, err := s.Evict("default", 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "default", "app")); err == nil {
		t.Fatal("empty directories remain")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "default")); err != nil {
		t.Fatalf("the org directory went: %v", err)
	}
}

func TestSummaries(t *testing.T) {
	s := New(t.TempDir(), nil)
	put(t, s, "a", "12")
	put(t, s, "b", "345")
	s.Put("default", "app", "deps", "x", strings.NewReader("1"), 0)
	s.Put("default", "web", "turbo", "y", strings.NewReader("1234"), 0)
	age(t, s, "app", "turbo", "a", time.Hour)
	all, err := s.Summaries("default", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("all: %+v %v", all, err)
	}
	if all[0].Project != "app" || all[0].Cache != "deps" || all[2].Project != "web" {
		t.Fatalf("order: %+v", all)
	}
	app, _ := s.Summaries("default", "app")
	if len(app) != 2 || app[1].Cache != "turbo" || app[1].Entries != 2 || app[1].Bytes != 5 || time.Since(app[1].LastUsed) > time.Minute {
		t.Fatalf("app: %+v", app)
	}
}

func TestSweepTmp(t *testing.T) {
	s := New(t.TempDir(), nil)
	os.MkdirAll(s.tmpDir(), 0o750)
	old, fresh := filepath.Join(s.tmpDir(), "old"), filepath.Join(s.tmpDir(), "fresh")
	os.WriteFile(old, []byte("x"), 0o600)
	os.WriteFile(fresh, []byte("x"), 0o600)
	at := time.Now().Add(-24 * time.Hour)
	os.Chtimes(old, at, at)
	s.SweepTmp(time.Now().Add(-time.Hour))
	if _, err := os.Stat(old); err == nil {
		t.Error("an old upload stayed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh upload went")
	}
	s.SweepTmp(time.Time{})
	if _, err := os.Stat(fresh); err == nil {
		t.Error("a zero cutoff keeps files")
	}
}
