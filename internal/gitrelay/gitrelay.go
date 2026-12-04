// Package gitrelay keeps one bare git mirror per project on the server. Clients upload bundles of
// the commits the mirror lacks; machines download bundles of a job's commit minus what they have.
//
// Every commit the mirror learns about gets a ref refs/pitlane/c/<sha>, so nothing is ever garbage
// collected and the most recent refs are the tips offered to clients during negotiation.
package gitrelay

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sunamity/pitlane/internal/api"
)

const (
	knownPrefix    = "refs/pitlane/c/"
	incomingPrefix = "refs/pitlane/incoming/"
	// MaxTips is how many recent commits negotiation offers.
	MaxTips = 64
)

type Relay struct {
	root, tmp string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New stores mirrors under root (<root>/<org>/<project>.git) and temporary bundles under tmp.
func New(root, tmp string) (*Relay, error) {
	for _, d := range []string{root, tmp} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return &Relay{root: root, tmp: tmp, locks: map[string]*sync.Mutex{}}, nil
}

func (r *Relay) dir(org, project string) string {
	return filepath.Join(r.root, org, project+".git")
}

// lock serializes writes to one mirror.
func (r *Relay) lock(dir string) func() {
	r.mu.Lock()
	l, ok := r.locks[dir]
	if !ok {
		l = &sync.Mutex{}
		r.locks[dir] = l
	}
	r.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func exists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	return err == nil
}

// git runs git against a bare repository, isolated from user and system configuration.
func git(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_ALL=") {
			env = append(env, kv)
		}
	}
	if dir != "" {
		env = append(env, "GIT_DIR="+dir)
	}
	cmd.Env = env
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// Version reports the git binary's version (for doctor).
func Version(ctx context.Context) (string, error) {
	out, err := git(ctx, "", nil, "--version")
	return strings.TrimSpace(out), err
}

func (r *Relay) ensure(ctx context.Context, dir string) error {
	if exists(dir) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}
	if _, err := git(ctx, "", nil, "init", "--quiet", "--bare", dir); err != nil {
		return err
	}
	_, err := git(ctx, dir, nil, "config", "gc.auto", "0")
	return err
}

// Has reports whether the project's mirror contains commit.
func (r *Relay) Has(ctx context.Context, org, project, commit string) (bool, error) {
	dir := r.dir(org, project)
	if !exists(dir) {
		return false, nil
	}
	_, err := git(ctx, dir, nil, "cat-file", "-e", commit+"^{commit}")
	return err == nil, nil
}

// Negotiate tells a client whether commit is present and which recent commits it may exclude.
func (r *Relay) Negotiate(ctx context.Context, org, project, commit string) (api.NegotiateResult, error) {
	res := api.NegotiateResult{Tips: []string{}}
	dir := r.dir(org, project)
	if !exists(dir) {
		return res, nil
	}
	var err error
	if res.Present, err = r.Has(ctx, org, project, commit); err != nil {
		return res, err
	}
	out, err := git(ctx, dir, nil, "for-each-ref", "--sort=-committerdate", "--count="+strconv.Itoa(MaxTips),
		"--format=%(objectname)", knownPrefix)
	if err != nil {
		return res, err
	}
	res.Tips = append(res.Tips, strings.Fields(out)...)
	return res, nil
}

// Upload verifies a bundle against the mirror and fetches its refs. It returns the commits the
// bundle's refs point at, now present in the mirror.
func (r *Relay) Upload(ctx context.Context, org, project string, body io.Reader) ([]string, error) {
	f, err := os.CreateTemp(r.tmp, "upload-*.bundle")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "reading the bundle: %v", err)
	}

	dir := r.dir(org, project)
	defer r.lock(dir)()
	if err := r.ensure(ctx, dir); err != nil {
		return nil, err
	}
	if _, err := git(ctx, dir, nil, "bundle", "verify", "--quiet", f.Name()); err != nil {
		return nil, api.E(api.CodeBadRequest, "git.negotiate, then bundle only commits after the tips it returns", "invalid bundle: %v", err)
	}
	heads, err := git(ctx, dir, nil, "bundle", "list-heads", f.Name())
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "invalid bundle: %v", err)
	}
	var refspecs []string
	for i, line := range strings.Split(strings.TrimSpace(heads), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		refspecs = append(refspecs, fmt.Sprintf("+%s:%s%d", fields[1], incomingPrefix, i))
	}
	if len(refspecs) == 0 {
		return nil, api.E(api.CodeBadRequest, "create the bundle with a ref, e.g. git bundle create x.bundle HEAD", "the bundle has no refs")
	}
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", f.Name()}, refspecs...)
	if _, err := git(ctx, dir, nil, args...); err != nil {
		return nil, api.E(api.CodeBadRequest, "", "fetching the bundle: %v", err)
	}

	// Keep a ref per commit (peeling annotated tags) and drop the staging refs.
	var commits []string
	var updates strings.Builder
	for i := range refspecs {
		ref := incomingPrefix + strconv.Itoa(i)
		if out, err := git(ctx, dir, nil, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			c := strings.TrimSpace(out)
			commits = append(commits, c)
			fmt.Fprintf(&updates, "update %s%s %s\n", knownPrefix, c, c)
		}
		fmt.Fprintf(&updates, "delete %s\n", ref)
	}
	if _, err := git(ctx, dir, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
		return nil, err
	}
	slices.Sort(commits)
	return slices.Compact(commits), nil
}

// Bundle is a temporary bundle file; Close removes it.
type Bundle struct {
	*os.File
	Size int64
}

func (b *Bundle) Close() error {
	b.File.Close()
	return os.Remove(b.Name())
}

// Bundle creates a bundle with the single ref `ref` pointing at commit, excluding everything
// reachable from the haves the mirror knows. It returns nil when the haves already contain commit.
func (r *Relay) Bundle(ctx context.Context, org, project, commit, ref string, haves []string) (*Bundle, error) {
	dir := r.dir(org, project)
	if ok, _ := r.Has(ctx, org, project, commit); !ok {
		return nil, fmt.Errorf("mirror %s/%s lacks commit %s", org, project, commit)
	}
	known, err := knownCommits(ctx, dir, haves)
	if err != nil {
		return nil, err
	}
	exclude := append([]string{"--not"}, known...)
	count, err := git(ctx, dir, nil, append([]string{"rev-list", "--count", commit}, exclude...)...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(count) == "0" {
		return nil, nil
	}

	f, err := os.CreateTemp(r.tmp, "job-*.bundle")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	fail := func(err error) (*Bundle, error) {
		os.Remove(path)
		return nil, err
	}

	unlock := r.lock(dir)
	_, err = git(ctx, dir, nil, "update-ref", ref, commit)
	if err == nil {
		// `bundle create` refuses to overwrite a file in some versions; let it create its own.
		os.Remove(path)
		_, err = git(ctx, dir, nil, append([]string{"bundle", "create", "--quiet", path, ref}, exclude...)...)
		if _, derr := git(ctx, dir, nil, "update-ref", "-d", ref); err == nil {
			err = derr
		}
	}
	unlock()
	if err != nil {
		return fail(err)
	}
	f, err = os.Open(path)
	if err != nil {
		return fail(err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return fail(err)
	}
	return &Bundle{File: f, Size: st.Size()}, nil
}

// knownCommits keeps the haves that are commits in the mirror.
func knownCommits(ctx context.Context, dir string, haves []string) ([]string, error) {
	if len(haves) == 0 {
		return nil, nil
	}
	out, err := git(ctx, dir, strings.NewReader(strings.Join(haves, "\n")+"\n"), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	var known []string
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 3 && f[1] == "commit" {
			known = append(known, f[0])
		}
	}
	return known, nil
}
