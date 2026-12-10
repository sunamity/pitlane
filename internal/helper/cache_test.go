package helper

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCacheList(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.tar.zst", "12345")
	writeFile(t, dir, "ab/cd/x", "12")
	writeFile(t, dir, ".pitlane-tmp-1", "partial")
	writeFile(t, dir, "bad name", "x")
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		t.Skip("no symlinks")
	}
	var out bytes.Buffer
	if err := CacheList(dir, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	sort.Strings(lines)
	if strings.Join(lines, "|") != "2\tab/cd/x|5\ta.tar.zst" {
		t.Fatalf("list: %q", lines)
	}
	out.Reset()
	if err := CacheList(filepath.Join(dir, "missing"), &out); err != nil || out.Len() != 0 {
		t.Fatalf("a missing directory lists %q (%v)", out.String(), err)
	}
}

func TestCacheInstallKeepsWhatIsThere(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "shared")
	writeFile(t, from, "new", "NEW")
	writeFile(t, from, "same", "from the server")
	writeFile(t, from, "d/e/f", "nested")
	writeFile(t, from, ".part-123", "never installed")
	writeFile(t, to, "same", "mine")
	if err := CacheInstall(from, to, "", ""); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"new": "NEW", "same": "mine", "d/e/f": "nested"} {
		if b, _ := os.ReadFile(filepath.Join(to, filepath.FromSlash(name))); string(b) != want {
			t.Errorf("%s = %q, want %q", name, b, want)
		}
	}
	if _, err := os.Stat(filepath.Join(to, ".part-123")); err == nil {
		t.Error("a temporary name was installed")
	}
	ents, _ := os.ReadDir(to)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".pitlane-tmp-") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
	// Installing again changes nothing and does not fail.
	if err := CacheInstall(from, to, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestCacheExport(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	writeFile(t, dir, "a", "AAA")
	writeFile(t, dir, "x/y/b", "BBB")
	writeFile(t, dir, "unlisted", "no")
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	names := filepath.Join(out, ".names")
	os.WriteFile(names, []byte("a\nx/y/b\ngone\n../escape\nlink\n/etc/passwd\n\n"), 0o644)
	if err := CacheExport(dir, out, names); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a": "AAA", "x/y/b": "BBB"} {
		if b, _ := os.ReadFile(filepath.Join(out, filepath.FromSlash(name))); string(b) != want {
			t.Errorf("%s = %q", name, b)
		}
	}
	for _, name := range []string{"unlisted", "link", "gone"} {
		if _, err := os.Lstat(filepath.Join(out, name)); err == nil {
			t.Errorf("%s was exported", name)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(out), "escape")); err == nil {
		t.Error("a name escaped the output directory")
	}
}

func TestCacheSubcommands(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "e1", "abc")
	var out, errb bytes.Buffer
	if err := run(t.Context(), []string{"cache-list", "--dir", dir}, &out, &errb); err != nil || out.String() != "3\te1\n" {
		t.Fatalf("cache-list: %q %v", out.String(), err)
	}
	for _, args := range [][]string{{"cache-list"}, {"cache-install"}, {"cache-export"}} {
		if err := run(t.Context(), args, &out, &errb); err == nil {
			t.Errorf("%v accepted without its directory", args)
		}
	}
}
