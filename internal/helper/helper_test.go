package helper

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes a file and commits it, returning the commit id.
func commit(t *testing.T, repo, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, repo, "git", "add", file)
	sh(t, repo, "git", "commit", "-q", "-m", file)
	return sh(t, repo, "git", "rev-parse", "HEAD")
}

func TestHavesAndCheckout(t *testing.T) {
	needGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	os.MkdirAll(repo, 0o755)
	sh(t, repo, "git", "init", "-q")
	c1 := commit(t, repo, "a.txt", "one\n")
	mirror := filepath.Join(tmp, "mirror")

	// An empty, uninitialised mirror is created and has no haves.
	var out bytes.Buffer
	if err := run(ctx, []string{"haves", "--mirror", mirror}, &out, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("haves of a new mirror: %q", out.String())
	}
	if got := sh(t, mirror, "git", "config", "gc.auto"); got != "0" {
		t.Fatalf("gc.auto = %q", got)
	}

	// Full bundle of c1, as the server would send with no haves.
	sh(t, repo, "git", "update-ref", "refs/pitlane/job/L1", c1)
	b1 := filepath.Join(tmp, "b1.bundle")
	sh(t, repo, "git", "bundle", "create", "-q", b1, "refs/pitlane/job/L1")
	ws1 := filepath.Join(tmp, "ws1")
	if err := run(ctx, []string{"checkout", "--mirror", mirror, "--bundle", b1, "--ref", "refs/pitlane/job/L1",
		"--commit", c1, "--workspace", ws1}, os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ws1, "a.txt")); string(b) != "one\n" {
		t.Fatalf("workspace a.txt = %q", b)
	}
	if head := sh(t, ws1, "git", "rev-parse", "HEAD"); head != c1 {
		t.Fatalf("HEAD %s want %s", head, c1)
	}
	if alt, _ := os.ReadFile(filepath.Join(ws1, ".git", "objects", "info", "alternates")); !strings.Contains(string(alt), mirror) {
		t.Fatalf("not a shared clone: alternates %q", alt)
	}
	out.Reset()
	run(ctx, []string{"haves", "--mirror", mirror}, &out, os.Stderr)
	if strings.TrimSpace(out.String()) != c1 {
		t.Fatalf("haves after c1: %q", out.String())
	}

	// Incremental bundle (c1 excluded, as the haves said); no --ref: every ref in it is fetched.
	c2 := commit(t, repo, "b.txt", "two\n")
	sh(t, repo, "git", "update-ref", "refs/pitlane/job/L2", c2)
	b2 := filepath.Join(tmp, "b2.bundle")
	sh(t, repo, "git", "bundle", "create", "-q", b2, "refs/pitlane/job/L2", "^"+c1)
	ws2 := filepath.Join(tmp, "ws2")
	if err := run(ctx, []string{"checkout", "--mirror", mirror, "--bundle", b2, "--commit", c2, "--workspace", ws2}, os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws2, "b.txt")); err != nil {
		t.Fatal(err)
	}

	// No bundle (server answered 204): the commit must already be there.
	ws3 := filepath.Join(tmp, "ws3")
	if err := run(ctx, []string{"checkout", "--mirror", mirror, "--bundle", filepath.Join(tmp, "missing"),
		"--commit", c1, "--workspace", ws3}, os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
	unknown := strings.Repeat("ab", 20)
	if err := run(ctx, []string{"checkout", "--mirror", mirror, "--bundle", filepath.Join(tmp, "missing"),
		"--commit", unknown, "--workspace", filepath.Join(tmp, "ws4")}, os.Stdout, os.Stderr); err == nil {
		t.Fatal("checkout of an unknown commit should fail")
	}
	if err := run(ctx, []string{"checkout", "--commit", "HEAD"}, os.Stdout, os.Stderr); err == nil {
		t.Fatal("a non-sha commit should be refused")
	}
	out.Reset()
	run(ctx, []string{"haves", "--mirror", mirror}, &out, os.Stderr)
	if got := strings.Fields(out.String()); len(got) != 2 {
		t.Fatalf("haves: %q", got)
	}
}

func TestPruneHaves(t *testing.T) {
	needGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	os.MkdirAll(repo, 0o755)
	sh(t, repo, "git", "init", "-q")
	var commits []string
	for i := 0; i < 5; i++ {
		// Distinct committer dates so "newest" is well defined.
		t.Setenv("GIT_COMMITTER_DATE", "2026-01-0"+string(rune('1'+i))+"T00:00:00Z")
		commits = append(commits, commit(t, repo, "f", strings.Repeat("x", i+1)))
	}
	for _, c := range commits {
		sh(t, repo, "git", "update-ref", HaveRefPrefix+c, c)
	}
	if err := pruneHaves(ctx, repo, 3); err != nil {
		t.Fatal(err)
	}
	left := strings.Fields(sh(t, repo, "git", "for-each-ref", "--format=%(objectname)", HaveRefPrefix))
	if len(left) != 3 {
		t.Fatalf("kept %d have-refs, want 3", len(left))
	}
	for _, c := range commits[2:] {
		found := false
		for _, l := range left {
			found = found || l == c
		}
		if !found {
			t.Fatalf("newest commit %s was pruned", c)
		}
	}
}

func TestParseUID(t *testing.T) {
	if u, g, err := parseUID("1000"); err != nil || u != 1000 || g != 1000 {
		t.Fatal(u, g, err)
	}
	if u, g, err := parseUID("1000:50"); err != nil || u != 1000 || g != 50 {
		t.Fatal(u, g, err)
	}
	if _, _, err := parseUID("node"); err == nil {
		t.Fatal("names are not uids")
	}
}
