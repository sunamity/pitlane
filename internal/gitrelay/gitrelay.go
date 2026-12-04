// Package gitrelay keeps one bare git mirror per project on the server. Clients upload bundles of
// the commits the mirror lacks; machines download bundles of a job's commit minus what they have.
//
// Every commit the mirror learns about gets a ref refs/pitlane/c/<sha>, so git never collects it
// on its own, and the most recent refs are the tips offered to clients during negotiation. Prune
// removes the refs of commits no stored job uses once they are older than the retention, then
// collects the objects only they kept alive.
package gitrelay

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	// Now is the clock for "last seen" times (tests set it). Default time.Now.
	Now func() time.Time

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// seenFile, inside a mirror, records when the server last saw each commit (upload, negotiate,
// submit): "<sha> <unix seconds>" lines, appended, compacted by Prune.
const seenFile = "pitlane-seen"

func (r *Relay) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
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

// Object is a git object at a path of a commit.
type Object struct{ Type, Hash string }

// Objects looks up paths of commit ("." is its root tree) in the project's mirror: each path's
// object type (tree, blob) and hash. A path the commit lacks has no entry. Image builds are keyed
// by these hashes (architecture §4, Images).
func (r *Relay) Objects(ctx context.Context, org, project, commit string, paths []string) (map[string]Object, error) {
	out := map[string]Object{}
	dir := r.dir(org, project)
	if len(paths) == 0 || !exists(dir) {
		return out, nil
	}
	var in strings.Builder
	for _, p := range paths {
		if strings.ContainsAny(p, "\n\r") {
			return nil, fmt.Errorf("gitrelay: path %q has a line break", p)
		}
		if p == "." {
			fmt.Fprintf(&in, "%s^{tree}\n", commit)
		} else {
			fmt.Fprintf(&in, "%s:%s\n", commit, p)
		}
	}
	res, err := git(ctx, dir, strings.NewReader(in.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(res, "\n"), "\n")
	if len(lines) != len(paths) {
		return nil, fmt.Errorf("gitrelay: cat-file answered %d lines for %d paths", len(lines), len(paths))
	}
	for i, line := range lines {
		// "<sha> <type>", or "<what> missing" / "<what> ambiguous"
		if f := strings.Fields(line); len(f) == 2 && f[1] != "missing" && f[1] != "ambiguous" {
			out[paths[i]] = Object{Type: f[1], Hash: f[0]}
		}
	}
	return out, nil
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
	if res.Present {
		// The client will submit it without uploading: keep it from being pruned meanwhile.
		if err := r.Touch(ctx, org, project, commit); err != nil {
			return res, err
		}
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
	commits = slices.Compact(commits)
	return commits, r.touchLocked(dir, commits...)
}

// Touch records that the server just saw these commits (a negotiate that found one, a submit),
// so Prune keeps them for another retention period even if no job uses them yet. A commit that
// is in the mirror only as an ancestor of an uploaded head also gets its own ref, so it no longer
// depends on that head's ref. Commits the mirror lacks are ignored.
func (r *Relay) Touch(ctx context.Context, org, project string, commits ...string) error {
	dir := r.dir(org, project)
	if !exists(dir) {
		return nil
	}
	defer r.lock(dir)()
	present, err := knownCommits(ctx, dir, commits)
	if err != nil {
		return err
	}
	if err := ensureRefs(ctx, dir, present); err != nil {
		return err
	}
	return r.touchLocked(dir, present...)
}

// ensureRefs gives each commit a refs/pitlane/c/<sha> ref (a no-op for those that have one).
func ensureRefs(ctx context.Context, dir string, commits []string) error {
	if len(commits) == 0 {
		return nil
	}
	var updates strings.Builder
	for _, c := range commits {
		fmt.Fprintf(&updates, "update %s%s %s\n", knownPrefix, c, c)
	}
	_, err := git(ctx, dir, strings.NewReader(updates.String()), "update-ref", "--stdin")
	return err
}

func (r *Relay) touchLocked(dir string, commits ...string) error {
	if len(commits) == 0 {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, seenFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	now := r.now().Unix()
	var b strings.Builder
	for _, c := range commits {
		fmt.Fprintf(&b, "%s %d\n", c, now)
	}
	_, err = f.WriteString(b.String())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Projects lists the projects of org that have a mirror.
func (r *Relay) Projects(org string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(r.root, org))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if name, ok := strings.CutSuffix(e.Name(), ".git"); ok && e.IsDir() {
			out = append(out, name)
		}
	}
	return out, nil
}

// Prune removes from a project's mirror the ref of every commit that keep does not contain and
// that was last seen (uploaded, negotiated, submitted, or committed, whichever is latest) before
// cutoff, plus leftover temporary refs. When it removed any, it runs `git gc --prune=now` on this
// mirror so the objects only those refs kept alive are deleted. It holds the mirror's lock, so
// no upload or bundle runs meanwhile. It returns how many commit refs it removed.
func (r *Relay) Prune(ctx context.Context, org, project string, keep map[string]bool, cutoff time.Time) (int, error) {
	dir := r.dir(org, project)
	if !exists(dir) {
		return 0, nil
	}
	defer r.lock(dir)()
	seen, err := readSeen(dir)
	if err != nil {
		return 0, err
	}
	// A job's commit may be in the mirror only as an ancestor of an uploaded head (no ref of its
	// own): give every kept commit a ref first, so dropping the head's ref cannot collect it.
	wanted := slices.Sorted(maps.Keys(keep))
	present, err := knownCommits(ctx, dir, wanted)
	if err != nil {
		return 0, err
	}
	if err := ensureRefs(ctx, dir, present); err != nil {
		return 0, err
	}
	out, err := git(ctx, dir, nil, "for-each-ref", "--format=%(refname) %(objectname) %(committerdate:unix)", "refs/pitlane/")
	if err != nil {
		return 0, err
	}
	var updates strings.Builder
	removed, temp := 0, 0
	kept := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		ref, sha := f[0], f[1]
		if !strings.HasPrefix(ref, knownPrefix) {
			// refs/pitlane/job/* and incoming/* only exist while the lock is held: a leftover.
			fmt.Fprintf(&updates, "delete %s\n", ref)
			temp++
			continue
		}
		last, _ := strconv.ParseInt(f[2], 10, 64)
		last = max(last, seen[sha])
		if keep[sha] || last >= cutoff.Unix() {
			kept[sha] = seen[sha]
			continue
		}
		fmt.Fprintf(&updates, "delete %s\n", ref)
		removed++
	}
	if removed+temp > 0 {
		if _, err := git(ctx, dir, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
			return 0, err
		}
	}
	if err := writeSeen(dir, kept); err != nil {
		return removed, err
	}
	if removed+temp > 0 {
		if _, err := git(ctx, dir, nil, "gc", "--quiet", "--prune=now"); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func readSeen(dir string) (map[string]int64, error) {
	b, err := os.ReadFile(filepath.Join(dir, seenFile))
	if os.IsNotExist(err) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	seen := map[string]int64{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if t, err := strconv.ParseInt(f[1], 10, 64); err == nil && t > seen[f[0]] {
			seen[f[0]] = t
		}
	}
	return seen, nil
}

// writeSeen replaces the seen file with the entries of kept commits that have one.
func writeSeen(dir string, kept map[string]int64) error {
	var b strings.Builder
	for _, sha := range slices.Sorted(maps.Keys(kept)) {
		if t := kept[sha]; t > 0 {
			fmt.Fprintf(&b, "%s %d\n", sha, t)
		}
	}
	tmp, err := os.CreateTemp(dir, seenFile+".*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(b.String())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, seenFile))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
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
//
// It holds the mirror's lock throughout, so Prune never collects objects it is reading.
func (r *Relay) Bundle(ctx context.Context, org, project, commit, ref string, haves []string) (*Bundle, error) {
	dir := r.dir(org, project)
	defer r.lock(dir)()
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

	_, err = git(ctx, dir, nil, "update-ref", ref, commit)
	if err == nil {
		// `bundle create` refuses to overwrite a file in some versions; let it create its own.
		os.Remove(path)
		_, err = git(ctx, dir, nil, append([]string{"bundle", "create", "--quiet", path, ref}, exclude...)...)
		if _, derr := git(ctx, dir, nil, "update-ref", "-d", ref); err == nil {
			err = derr
		}
	}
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
