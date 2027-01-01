// Package gitsnap turns the caller's work tree into a commit (without touching the real index or
// HEAD) and uploads whatever the server is missing as a git bundle.
package gitsnap

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Fixed identity and date make a snapshot of the same tree on the same HEAD the same commit.
const (
	Message = "pitlane snapshot"
	Name    = "pitlane"
	Email   = "pitlane@localhost"
	Date    = "946684800 +0000" // 2000-01-01T00:00:00Z
)

func git(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "LC_ALL=C"), env...) // stable messages to match on
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// Toplevel returns the root of the work tree containing dir.
func Toplevel(ctx context.Context, dir string) (string, error) {
	top, err := git(ctx, dir, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not inside a git work tree: %w", dir, err)
	}
	return top, nil
}

// Head returns the full object name of HEAD.
func Head(ctx context.Context, dir string) (string, error) {
	h, err := git(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || h == "" {
		return "", errors.New("the repository has no commits yet: commit once, then retry")
	}
	return h, nil
}

// Snapshot returns a commit whose tree is the work tree of dir as `git add -A` would stage it
// (ignored files excluded). A clean tree gives HEAD itself; otherwise a child of HEAD with a fixed
// author, committer, date and message, so the same dirty tree always gives the same commit.
func Snapshot(ctx context.Context, dir string) (string, error) {
	top, err := Toplevel(ctx, dir)
	if err != nil {
		return "", err
	}
	head, err := Head(ctx, top)
	if err != nil {
		return "", err
	}
	idx, err := git(ctx, top, nil, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "pitlane-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	tmpIdx := filepath.Join(tmpDir, "index")
	if b, err := os.ReadFile(idx); err == nil {
		if err := os.WriteFile(tmpIdx, b, 0o600); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	} // no index: git starts from an empty one at the (nonexistent) temp path
	env := []string{"GIT_INDEX_FILE=" + tmpIdx}
	if _, err := git(ctx, top, env, nil, "add", "-A"); err != nil {
		return "", err
	}
	tree, err := git(ctx, top, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	headTree, err := git(ctx, top, nil, nil, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", err
	}
	if tree == headTree {
		return head, nil
	}
	id := []string{
		"GIT_AUTHOR_NAME=" + Name, "GIT_AUTHOR_EMAIL=" + Email, "GIT_AUTHOR_DATE=" + Date,
		"GIT_COMMITTER_NAME=" + Name, "GIT_COMMITTER_EMAIL=" + Email, "GIT_COMMITTER_DATE=" + Date,
	}
	return git(ctx, top, id, nil, "commit-tree", "--no-gpg-sign", tree, "-p", head, "-m", Message)
}

// Uploader is the part of the API client Upload needs.
type Uploader interface {
	Negotiate(ctx context.Context, project, commit string) (api.NegotiateResult, error)
	Upload(ctx context.Context, project string, bundle io.Reader) (api.UploadResult, error)
}

// UploadRetryDelay is the first wait before retrying an upload the server answered `busy` (it
// doubles up to 10 s, for uploadRetries tries: about two minutes). A variable for tests.
var UploadRetryDelay = time.Second

const uploadRetries = 15

// Upload makes sure the server's mirror of project has commit (from the repository at dir). It
// returns whether a bundle was sent.
func Upload(ctx context.Context, u Uploader, project, dir, commit string) (bool, error) {
	neg, err := u.Negotiate(ctx, project, commit)
	if err != nil {
		return false, err
	}
	if neg.Present {
		return false, nil
	}
	haves, err := localCommits(ctx, dir, neg.Tips)
	if err != nil {
		return false, err
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	ref := "refs/pitlane/upload/" + hex.EncodeToString(rb[:])
	if _, err := git(ctx, dir, nil, nil, "update-ref", ref, commit); err != nil {
		return false, err
	}
	defer git(context.WithoutCancel(ctx), dir, nil, nil, "update-ref", "-d", ref) //nolint:errcheck

	tmpDir, err := os.MkdirTemp("", "pitlane-bundle-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmpDir)
	path := filepath.Join(tmpDir, "upload.bundle")
	args := []string{"bundle", "create", "-q", path, ref}
	if len(haves) > 0 {
		args = append(args, "--not")
		args = append(args, haves...)
	}
	if _, err := git(ctx, dir, nil, nil, args...); err != nil {
		if strings.Contains(err.Error(), "empty bundle") {
			return false, nil // commit is reachable from a tip the server has
		}
		return false, err
	}
	f, err := os.Open(path) // git writes via a lock file and rename: open only now
	if err != nil {
		return false, err
	}
	defer f.Close()
	var res api.UploadResult
	// The server limits concurrent uploads; a `busy` answer means try again shortly.
	for wait, tries := UploadRetryDelay, 0; ; tries++ {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		res, err = u.Upload(ctx, project, f)
		if !api.IsCode(err, api.CodeBusy) || tries >= uploadRetries {
			break
		}
		select {
		case <-ctx.Done():
			return true, err
		case <-time.After(wait):
		}
		wait = min(2*wait, 10*time.Second)
	}
	if err != nil {
		return true, err
	}
	for _, c := range res.Commits {
		if c == commit {
			return true, nil
		}
	}
	if neg, err := u.Negotiate(ctx, project, commit); err == nil && neg.Present {
		return true, nil
	}
	return true, &api.Error{Code: api.CodeCommitMissing, Message: fmt.Sprintf("server did not confirm commit %s after upload", commit), Next: "git.negotiate"}
}

func isHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// localCommits keeps the tips that are well-formed object names of commits present locally.
func localCommits(ctx context.Context, dir string, tips []string) ([]string, error) {
	var in strings.Builder
	n := 0
	for _, t := range tips {
		if isHex(t) {
			in.WriteString(t + "\n")
			n++
		}
	}
	if n == 0 {
		return nil, nil
	}
	out, err := git(ctx, dir, nil, strings.NewReader(in.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	var have []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "commit" {
			have = append(have, f[0])
		}
	}
	return have, nil
}

// Resolve turns a revision (a full object name is returned as is) into a commit's object name.
func Resolve(ctx context.Context, dir, rev string) (string, error) {
	if isHex(rev) {
		return strings.ToLower(rev), nil
	}
	c, err := git(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil || c == "" {
		return "", fmt.Errorf("%q is not a commit in %s", rev, dir)
	}
	return c, nil
}

// Where returns the checkout's branch and its origin remote as host/path without credentials,
// for SubmitRequest.Branch and Repo. Either is "" when unknown: a detached HEAD, no origin, a
// local remote, or any git error. It never fails.
func Where(ctx context.Context, dir string) (branch, repo string) {
	if b, err := git(ctx, dir, nil, nil, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && b != "HEAD" {
		branch = b
	}
	if u, err := git(ctx, dir, nil, nil, "remote", "get-url", "origin"); err == nil {
		repo = RemoteRepo(u)
	}
	return branch, repo
}

// RemoteRepo reduces a git remote URL to host/path: the scheme, user, password, port and a
// trailing .git dropped. scp-like remotes (git@host:owner/name.git) work too. Local paths and
// file:// URLs give "".
func RemoteRepo(remote string) string {
	remote = strings.TrimSpace(remote)
	var host, path string
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		if u.Scheme == "file" {
			return ""
		}
		host, path = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(remote, ":"); ok && !strings.Contains(at, "/") && !strings.HasPrefix(rest, "//") {
		// scp-like: [user@]host:path
		if i := strings.LastIndex(at, "@"); i >= 0 {
			at = at[i+1:]
		}
		host, path = at, rest
	} else {
		return ""
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

// MergeBase returns the best common ancestor of two commits.
func MergeBase(ctx context.Context, dir, a, b string) (string, error) {
	return git(ctx, dir, nil, nil, "merge-base", a, b)
}

// Diff returns the patch from commit from to commit to as `git apply --binary` takes it (binary
// files included, no renames, whatever the user's diff settings).
func Diff(ctx context.Context, dir, from, to string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotePath=false", "diff", "--binary", "--full-index", "--no-color",
		"--no-ext-diff", "--no-renames", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", from, to)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git diff: %s", cmp.Or(strings.TrimSpace(errb.String()), err.Error()))
	}
	return out.String(), nil // untrimmed: git apply needs the last newline
}
