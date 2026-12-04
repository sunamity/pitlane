package gitsnap

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func isolate(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "tester")
		t.Setenv("GIT_"+k+"_EMAIL", "tester@example.invalid")
	}
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T) string {
	isolate(t)
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "a.txt"), "a\n")
	write(t, filepath.Join(dir, ".gitignore"), "ignored/\n")
	run(t, dir, "add", "-A")
	run(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func TestSnapshotCleanIsHead(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	c, err := Snapshot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if head := run(t, dir, "rev-parse", "HEAD"); c != head {
		t.Fatalf("clean snapshot %s != HEAD %s", c, head)
	}
	// ignored files do not make the tree dirty
	write(t, filepath.Join(dir, "ignored", "x"), "x")
	if c2, _ := Snapshot(ctx, dir); c2 != c {
		t.Fatal("ignored file changed the snapshot")
	}
}

func TestSnapshotDirtyDeterministic(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	head := run(t, dir, "rev-parse", "HEAD")
	write(t, filepath.Join(dir, "a.txt"), "changed\n")
	write(t, filepath.Join(dir, "sub", "new.txt"), "new\n")
	os.WriteFile(filepath.Join(dir, "sub", "staged.txt"), []byte("s"), 0o644)
	run(t, dir, "add", "sub/staged.txt") // something already in the real index
	statusBefore := run(t, dir, "status", "--porcelain")

	t.Setenv("TZ", "America/New_York")
	c1, err := Snapshot(ctx, filepath.Join(dir, "sub")) // from a subdirectory
	if err != nil {
		t.Fatal(err)
	}
	// signing configured must not change (or break) the snapshot
	run(t, dir, "config", "commit.gpgsign", "true")
	run(t, dir, "config", "gpg.program", "false")
	c2, err := Snapshot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if c1 != c2 || c1 == head {
		t.Fatalf("snapshots %s %s (head %s)", c1, c2, head)
	}
	if run(t, dir, "rev-parse", c1+"^") != head {
		t.Fatal("parent is not HEAD")
	}
	raw := run(t, dir, "cat-file", "-p", c1)
	for _, want := range []string{"author pitlane <pitlane@localhost> 946684800 +0000", "committer pitlane <pitlane@localhost> 946684800 +0000", "\n\npitlane snapshot"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("commit lacks %q:\n%s", want, raw)
		}
	}
	files := run(t, dir, "ls-tree", "-r", "--name-only", c1)
	if !strings.Contains(files, "sub/new.txt") || !strings.Contains(files, "sub/staged.txt") {
		t.Fatalf("tree: %s", files)
	}
	if got := run(t, dir, "show", c1+":a.txt"); got != "changed" {
		t.Fatalf("a.txt = %q", got)
	}
	// real index, HEAD and status untouched
	if run(t, dir, "status", "--porcelain") != statusBefore || run(t, dir, "rev-parse", "HEAD") != head {
		t.Fatal("snapshot changed the repository state")
	}
	// a deleted file is reflected
	os.Remove(filepath.Join(dir, "a.txt"))
	c3, _ := Snapshot(ctx, dir)
	if strings.Contains(run(t, dir, "ls-tree", "-r", "--name-only", c3), "a.txt") {
		t.Fatal("deleted file still in snapshot")
	}
}

func TestSnapshotWorktreeAndErrors(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	wt := filepath.Join(t.TempDir(), "wt")
	run(t, dir, "worktree", "add", "-q", wt)
	write(t, filepath.Join(wt, "w.txt"), "w")
	c, err := Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run(t, wt, "ls-tree", "-r", "--name-only", c), "w.txt") {
		t.Fatal("worktree file missing")
	}

	empty := t.TempDir()
	run(t, empty, "init", "-q")
	if _, err := Snapshot(ctx, empty); err == nil || !strings.Contains(err.Error(), "no commits") {
		t.Fatalf("unborn: %v", err)
	}
	if _, err := Snapshot(ctx, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not inside a git work tree") {
		t.Fatalf("not a repo: %v", err)
	}
}

// fakeRelay is a server mirror backed by a bare repository.
type fakeRelay struct {
	t       *testing.T
	mirror  string
	uploads [][]byte
	extra   []string
}

func (f *fakeRelay) Negotiate(ctx context.Context, project, commit string) (api.NegotiateResult, error) {
	err := exec.Command("git", "-C", f.mirror, "cat-file", "-e", commit+"^{commit}").Run()
	var tips []string
	if out := run(f.t, f.mirror, "for-each-ref", "--format=%(objectname)"); out != "" {
		tips = strings.Split(out, "\n")
	}
	return api.NegotiateResult{Present: err == nil, Tips: append(tips, f.extra...)}, nil
}

func (f *fakeRelay) Upload(ctx context.Context, project string, r io.Reader) (api.UploadResult, error) {
	b, _ := io.ReadAll(r)
	f.uploads = append(f.uploads, b)
	p := filepath.Join(f.t.TempDir(), "in.bundle")
	os.WriteFile(p, b, 0o600)
	run(f.t, f.mirror, "bundle", "verify", "-q", p)
	run(f.t, f.mirror, "fetch", "-q", p, "refs/pitlane/upload/*:refs/heads/up/*")
	var res api.UploadResult
	for _, l := range strings.Split(run(f.t, f.mirror, "bundle", "list-heads", p), "\n") {
		res.Commits = append(res.Commits, strings.Fields(l)[0])
	}
	return res, nil
}

func TestUploadBundleFlow(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	mirror := t.TempDir()
	run(t, mirror, "init", "-q", "--bare")
	f := &fakeRelay{t: t, mirror: mirror, extra: []string{"not-hex", strings.Repeat("ab", 20)}}

	head := run(t, dir, "rev-parse", "HEAD")
	sent, err := Upload(ctx, f, "p", dir, head)
	if err != nil || !sent {
		t.Fatalf("first upload sent=%v err=%v", sent, err)
	}

	// second time: present, nothing sent
	if sent, err := Upload(ctx, f, "p", dir, head); err != nil || sent {
		t.Fatalf("present: sent=%v err=%v", sent, err)
	}

	// a dirty snapshot only ships what the mirror lacks (HEAD is a prerequisite)
	write(t, filepath.Join(dir, "big.txt"), strings.Repeat("x", 1000))
	snap, _ := Snapshot(ctx, dir)
	sent, err = Upload(ctx, f, "p", dir, snap)
	if err != nil || !sent {
		t.Fatalf("snapshot upload sent=%v err=%v", sent, err)
	}
	b := f.uploads[1]
	if !bytes.Contains(b[:bytes.Index(b, []byte("\n\n"))], []byte("-"+head)) {
		t.Fatalf("bundle does not exclude HEAD:\n%s", b[:bytes.Index(b, []byte("\n\n"))])
	}
	if err := exec.Command("git", "-C", mirror, "cat-file", "-e", snap+"^{commit}").Run(); err != nil {
		t.Fatal("mirror lacks snapshot")
	}
	// temp refs are gone
	if refs := run(t, dir, "for-each-ref", "refs/pitlane/"); refs != "" {
		t.Fatalf("leftover refs: %s", refs)
	}
}

type lyingRelay struct{ fakeRelay }

func (l *lyingRelay) Upload(ctx context.Context, project string, r io.Reader) (api.UploadResult, error) {
	io.Copy(io.Discard, r)
	return api.UploadResult{}, nil
}

func TestUploadUnconfirmed(t *testing.T) {
	dir := newRepo(t)
	mirror := t.TempDir()
	run(t, mirror, "init", "-q", "--bare")
	l := &lyingRelay{fakeRelay{t: t, mirror: mirror}}
	_, err := Upload(context.Background(), l, "p", dir, run(t, dir, "rev-parse", "HEAD"))
	if !api.IsCode(err, api.CodeCommitMissing) {
		t.Fatalf("err %v", err)
	}
}

// busyRelay answers the first uploads with `busy`, as a server at its upload limit does.
type busyRelay struct {
	fakeRelay
	busy  int
	tries int
}

func (b *busyRelay) Upload(ctx context.Context, project string, r io.Reader) (api.UploadResult, error) {
	b.tries++
	if b.busy > 0 {
		b.busy--
		io.Copy(io.Discard, r) // the whole body was read: a retry must resend it from the start
		return api.UploadResult{}, api.E(api.CodeBusy, "retry", "too many uploads")
	}
	return b.fakeRelay.Upload(ctx, project, r)
}

func TestUploadRetriesBusy(t *testing.T) {
	old := UploadRetryDelay
	UploadRetryDelay = time.Millisecond
	defer func() { UploadRetryDelay = old }()
	dir := newRepo(t)
	mirror := t.TempDir()
	run(t, mirror, "init", "-q", "--bare")
	b := &busyRelay{fakeRelay: fakeRelay{t: t, mirror: mirror}, busy: 2}
	head := run(t, dir, "rev-parse", "HEAD")
	if sent, err := Upload(context.Background(), b, "p", dir, head); err != nil || !sent || b.tries != 3 {
		t.Fatalf("sent=%v err=%v tries=%d", sent, err, b.tries)
	}
}

func TestRemoteRepo(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/example-org/app.git":                        "github.com/example-org/app",
		"https://user:ghp_secret@github.com/example-org/app.git":        "github.com/example-org/app",
		"https://oauth2:token@GitLab.example.com:8443/grp/sub/app.git/": "gitlab.example.com/grp/sub/app",
		"git@github.com:example-org/app.git":                            "github.com/example-org/app",
		"github.com:example-org/app":                                    "github.com/example-org/app",
		"ssh://git@git.example.com:2222/example-org/app.git":            "git.example.com/example-org/app",
		"git://git.example.com/app":                                     "git.example.com/app",
		"/srv/git/app.git":                                              "",
		"../app":                                                        "",
		"file:///srv/git/app.git":                                       "",
		"":                                                              "",
	} {
		if got := RemoteRepo(in); got != want {
			t.Errorf("RemoteRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWhere(t *testing.T) {
	dir := newRepo(t)
	if b, r := Where(context.Background(), dir); b == "" || r != "" {
		t.Fatalf("no origin: %q %q", b, r)
	}
	run(t, dir, "checkout", "-q", "-b", "feature/vat")
	run(t, dir, "remote", "add", "origin", "https://bot:secret@git.example.com/example-org/app.git")
	if b, r := Where(context.Background(), dir); b != "feature/vat" || r != "git.example.com/example-org/app" {
		t.Fatalf("branch and origin: %q %q", b, r)
	}
	run(t, dir, "checkout", "-q", "--detach")
	if b, _ := Where(context.Background(), dir); b != "" {
		t.Fatalf("detached: %q", b)
	}
	if b, r := Where(context.Background(), t.TempDir()); b != "" || r != "" {
		t.Fatalf("not a repo: %q %q", b, r)
	}
}
