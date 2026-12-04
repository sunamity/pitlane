// Package gittest builds throwaway git repositories for tests.
package gittest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Repo is a temporary repository (a work tree, or bare for fetch targets).
type Repo struct {
	t   *testing.T
	Dir string
	n   int
}

// New creates a repository with a work tree.
func New(t *testing.T) *Repo {
	r := &Repo{t: t, Dir: t.TempDir()}
	r.Git("init", "--quiet", "-b", "main")
	return r
}

// NewBare creates a bare repository.
func NewBare(t *testing.T) *Repo {
	r := &Repo{t: t, Dir: t.TempDir()}
	r.Git("init", "--quiet", "--bare")
	return r
}

// Git runs git in the repository and returns trimmed stdout.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	// Distinct, increasing dates keep "most recent commit" orderings deterministic.
	date := "2026-01-01T00:00:00Z"
	if r.n > 0 {
		date = fmt.Sprintf("2026-01-01T00:%02d:%02dZ", r.n/60, r.n%60)
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.Output()
	if err != nil {
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			msg = string(ee.Stderr)
		}
		r.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(string(out))
}

// Commit writes a file and commits it, returning the commit hash.
func (r *Repo) Commit() string {
	r.t.Helper()
	r.n++
	name := "file" + strconv.Itoa(r.n) + ".txt"
	if err := os.WriteFile(filepath.Join(r.Dir, name), []byte(name+"\n"), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.Git("add", name)
	r.Git("commit", "--quiet", "-m", "commit "+strconv.Itoa(r.n))
	return r.Git("rev-parse", "HEAD")
}

// Bundle returns a bundle of rev (a ref such as HEAD) excluding the given commits.
func (r *Repo) Bundle(rev string, not ...string) []byte {
	r.t.Helper()
	path := filepath.Join(r.t.TempDir(), "x.bundle")
	args := []string{"bundle", "create", "--quiet", path, rev}
	if len(not) > 0 {
		args = append(append(args, "--not"), not...)
	}
	r.Git(args...)
	b, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	return b
}

// FetchBundle fetches all refs of a bundle into refs/fetched/* and returns the fetched commits.
func (r *Repo) FetchBundle(b []byte) []string {
	r.t.Helper()
	path := filepath.Join(r.t.TempDir(), "in.bundle")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.Git("fetch", "--quiet", path, "+refs/*:refs/fetched/*")
	return strings.Fields(r.Git("for-each-ref", "--format=%(objectname)", "refs/fetched/"))
}
