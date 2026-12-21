// Package helper is the code that runs inside the short-lived helper container (from the
// pitlane-base image, as `pitlane helper …`). It keeps the machine's per-project git mirror volume
// and fills a job's workspace volume from it, so the code never sits on the host filesystem and the
// host needs no git.
package helper

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

const (
	// HaveRefPrefix holds one ref per commit the mirror received, so recent commits stay reachable
	// and can be advertised as haves.
	HaveRefPrefix = "refs/pitlane/have/"
	// MaxHaves is how many tips `haves` prints (the server excludes them from the bundle).
	MaxHaves = 64
	// KeepHaveRefs is how many have-refs `checkout` keeps (newest by commit date).
	KeepHaveRefs = 200
)

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Main runs a helper subcommand: haves | checkout | chown | cache-list | cache-install |
// cache-export | snapshot-list | snapshot-install | snapshot-stage | snapshot-export.
func Main(ctx context.Context, args []string) error {
	return run(ctx, args, os.Stdout, os.Stderr)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: pitlane helper haves|checkout|chown|cache-list|cache-install|cache-export|snapshot-list|snapshot-install|snapshot-stage|snapshot-export [flags]")
	}
	switch args[0] {
	case "haves":
		fs := flag.NewFlagSet("haves", flag.ContinueOnError)
		fs.SetOutput(stderr)
		mirror := fs.String("mirror", "/git", "bare mirror directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		tips, err := Haves(ctx, *mirror)
		if err != nil {
			return err
		}
		for _, t := range tips {
			fmt.Fprintln(stdout, t)
		}
		return nil
	case "checkout":
		fs := flag.NewFlagSet("checkout", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var o CheckoutOptions
		fs.StringVar(&o.Mirror, "mirror", "/git", "bare mirror directory")
		fs.StringVar(&o.Bundle, "bundle", "/in/bundle", "git bundle to fetch first (skipped if missing)")
		fs.StringVar(&o.Ref, "ref", "", "ref inside the bundle (default: every ref in it)")
		fs.StringVar(&o.Commit, "commit", "", "commit to check out (required)")
		fs.StringVar(&o.Workspace, "workspace", "/workspace", "workspace directory")
		fs.StringVar(&o.UID, "uid", "", "chown the workspace to uid[:gid] (for non-root job images)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return Checkout(ctx, o, stderr)
	case "chown":
		// After a job image is built from the workspace, its user gets the workspace.
		fs := flag.NewFlagSet("chown", flag.ContinueOnError)
		fs.SetOutput(stderr)
		workspace := fs.String("workspace", "/workspace", "workspace directory")
		owner := fs.String("uid", "", "uid[:gid] (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		uid, gid, err := parseUID(*owner)
		if err != nil {
			return err
		}
		return chownTree(*workspace, uid, gid)
	case "cache-list":
		fs := flag.NewFlagSet("cache-list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dir := fs.String("dir", "", "synced cache directory (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *dir == "" {
			return errors.New("cache-list: --dir is required")
		}
		return CacheList(*dir, stdout)
	case "cache-install":
		fs := flag.NewFlagSet("cache-install", flag.ContinueOnError)
		fs.SetOutput(stderr)
		from := fs.String("from", "/stage", "directory holding the entries to install")
		to := fs.String("to", "", "synced cache directory (required)")
		root := fs.String("root", "", "the cache volume's mount point")
		owner := fs.String("uid", "", "give what is created to uid[:gid] (for non-root job images)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *to == "" {
			return errors.New("cache-install: --to is required")
		}
		return CacheInstall(*from, *to, *root, *owner)
	case "cache-export":
		fs := flag.NewFlagSet("cache-export", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dir := fs.String("dir", "", "synced cache directory (required)")
		out := fs.String("out", "/stage", "directory to copy the entries to")
		names := fs.String("names", "/stage/.names", "file listing the entry names, one per line")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *dir == "" {
			return errors.New("cache-export: --dir is required")
		}
		return CacheExport(*dir, *out, *names)
	case "snapshot-list":
		fs := flag.NewFlagSet("snapshot-list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dir := fs.String("dir", "/snapshots", "the machine's copy of the snapshot cache")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return SnapshotList(*dir, stdout)
	case "snapshot-install":
		fs := flag.NewFlagSet("snapshot-install", flag.ContinueOnError)
		fs.SetOutput(stderr)
		from := fs.String("from", "/stage", "directory holding the downloaded entries")
		to := fs.String("to", "/snapshots", "the machine's copy of the snapshot cache")
		sums := fs.String("sums", "/stage/.sums", `"<sha256>  <key>.tar" lines: the entries to install and their digests`)
		keep := fs.String("keep", "", "comma-separated keys to keep with --prune")
		prune := fs.Bool("prune", false, "remove the entries --keep does not list")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var keys []string
		if *keep != "" {
			keys = strings.Split(*keep, ",")
		}
		return SnapshotInstall(*from, *to, *sums, keys, *prune, stdout)
	case "snapshot-stage":
		fs := flag.NewFlagSet("snapshot-stage", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dir := fs.String("dir", "/staging", "the producer's staging directory")
		owner := fs.String("uid", "", "give it to uid[:gid] (for non-root job images)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return SnapshotStage(*dir, *owner)
	case "snapshot-export":
		fs := flag.NewFlagSet("snapshot-export", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dir := fs.String("dir", "/staging", "the producer's staging directory")
		out := fs.String("out", "/stage", "directory to copy the entries to")
		max := fs.Int("max", api.MaxSnapshotCandidates, "at most this many entries")
		entryMax := fs.Int64("entry-max", 0, "skip entries larger than this many bytes (0: no bound)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return SnapshotExport(*dir, *out, *max, *entryMax, stdout)
	}
	return fmt.Errorf("unknown helper command %q (want haves, checkout, chown, cache-list, cache-install, cache-export, snapshot-list, snapshot-install, snapshot-stage or snapshot-export)", args[0])
}

// git runs git with args and returns trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// EnsureMirror initialises a bare mirror at dir if it is not one yet. gc stays off: objects are
// never pruned, so concurrent workspaces that borrow them (clone --shared) never lose them.
func EnsureMirror(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := git(ctx, "", "init", "--bare", "--quiet", dir); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"core.logAllRefUpdates", "false"}} {
		if _, err := git(ctx, dir, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// Haves returns up to MaxHaves commits the mirror has, newest first.
func Haves(ctx context.Context, mirror string) ([]string, error) {
	if err := EnsureMirror(ctx, mirror); err != nil {
		return nil, err
	}
	out, err := git(ctx, mirror, "for-each-ref", "--sort=-committerdate",
		"--format=%(objectname) %(objecttype)", "refs/")
	if err != nil {
		return nil, err
	}
	var tips []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || f[1] != "commit" || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		tips = append(tips, f[0])
		if len(tips) == MaxHaves {
			break
		}
	}
	return tips, nil
}

type CheckoutOptions struct {
	Mirror, Bundle, Ref, Commit, Workspace, UID string
}

// Checkout fetches the bundle (if present) into the mirror, records the commit as a have-ref,
// prunes old have-refs, and checks the commit out (detached) into the workspace as a shared clone.
func Checkout(ctx context.Context, o CheckoutOptions, log io.Writer) error {
	if !shaRE.MatchString(o.Commit) {
		return fmt.Errorf("--commit must be a full object name, got %q", o.Commit)
	}
	if err := EnsureMirror(ctx, o.Mirror); err != nil {
		return err
	}
	// The workspace and mirror volumes are owned by whoever created them; this process is the only
	// git user in the helper container, so trust every directory here.
	if _, err := git(ctx, "", "config", "--global", "--add", "safe.directory", "*"); err != nil {
		fmt.Fprintf(log, "warning: %v\n", err)
	}
	haveRef := HaveRefPrefix + o.Commit
	if fi, err := os.Stat(o.Bundle); err == nil && !fi.IsDir() {
		refs := []string{o.Ref}
		if o.Ref == "" {
			heads, err := git(ctx, o.Mirror, "bundle", "list-heads", o.Bundle)
			if err != nil {
				return err
			}
			refs = nil
			for _, l := range strings.Split(heads, "\n") {
				if f := strings.Fields(l); len(f) == 2 {
					refs = append(refs, f[1])
				}
			}
		}
		// Fetch into a scratch ref per bundle ref, then pin the commit under its have-ref.
		args := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", o.Bundle}
		for i, r := range refs {
			args = append(args, fmt.Sprintf("+%s:refs/pitlane/incoming/%d", r, i))
		}
		if _, err := git(ctx, o.Mirror, args...); err != nil {
			return err
		}
		for i := range refs {
			git(ctx, o.Mirror, "update-ref", "-d", fmt.Sprintf("refs/pitlane/incoming/%d", i))
		}
	}
	if _, err := git(ctx, o.Mirror, "cat-file", "-e", o.Commit+"^{commit}"); err != nil {
		return fmt.Errorf("commit %s is not in the mirror after fetching the bundle", o.Commit)
	}
	if _, err := git(ctx, o.Mirror, "update-ref", haveRef, o.Commit); err != nil {
		return err
	}
	if err := pruneHaves(ctx, o.Mirror, KeepHaveRefs); err != nil {
		fmt.Fprintf(log, "warning: prune have-refs: %v\n", err)
	}

	if err := os.MkdirAll(o.Workspace, 0o755); err != nil {
		return err
	}
	// A shared clone borrows the mirror's objects through alternates (the job container mounts the
	// mirror read-only at the same path). The mirror has no branches, so the clone has none either;
	// the commit is reachable through the alternates and checked out detached.
	if _, err := git(ctx, "", "clone", "--quiet", "--shared", "--no-checkout", o.Mirror, o.Workspace); err != nil {
		return err
	}
	if _, err := git(ctx, o.Workspace, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", o.Commit); err != nil {
		return err
	}
	if o.UID != "" {
		uid, gid, err := parseUID(o.UID)
		if err != nil {
			return err
		}
		if err := chownTree(o.Workspace, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func pruneHaves(ctx context.Context, mirror string, keep int) error {
	out, err := git(ctx, mirror, "for-each-ref", "--sort=-committerdate", "--format=%(refname)", HaveRefPrefix)
	if err != nil {
		return err
	}
	if out == "" {
		return nil
	}
	refs := strings.Split(out, "\n")
	if len(refs) <= keep {
		return nil
	}
	var in strings.Builder
	for _, r := range refs[keep:] {
		fmt.Fprintf(&in, "delete %s\n", r)
	}
	cmd := exec.CommandContext(ctx, "git", "update-ref", "--stdin")
	cmd.Dir = mirror
	cmd.Stdin = strings.NewReader(in.String())
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git update-ref --stdin: %v: %s", err, b)
	}
	return nil
}

func parseUID(s string) (uid, gid int, err error) {
	u, g, hasG := strings.Cut(s, ":")
	if uid, err = strconv.Atoi(u); err != nil || uid < 0 {
		return 0, 0, fmt.Errorf("--uid wants uid[:gid], got %q", s)
	}
	gid = uid
	if hasG {
		if gid, err = strconv.Atoi(g); err != nil || gid < 0 {
			return 0, 0, fmt.Errorf("--uid wants uid[:gid], got %q", s)
		}
	}
	return uid, gid, nil
}

func chownTree(root string, uid, gid int) error {
	return filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}
