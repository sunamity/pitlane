package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/server"
)

func (a *App) cmdRelease(ctx context.Context, args []string) int {
	const usage = "Usage: pitlane release next [--project P]\n       pitlane release fetch [--version vX.Y.Z] [--repo owner/name] [--config serve.yaml] [--dir DIR] [--keep N]"
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, usage)
		return ExitUsage
	}
	switch args[0] {
	case "next":
		return a.releaseNext(ctx, args[1:])
	case "fetch":
		return a.releaseFetch(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown release command %q\n%s\n", args[0], usage)
	return ExitUsage
}

// releaseFetch downloads the release binaries, install.sh, SHA256SUMS and SHA256SUMS.sig with
// the gh CLI (its existing login reaches a private repository), verifies the signature of
// SHA256SUMS with the release key built into this binary and each file against SHA256SUMS, and
// only then moves them into downloads_dir/<version>/ and links each into downloads_dir itself,
// where GET /dl/{file} serves them and GET /install.sh serves the release's installer. An optional
// file (the macOS app) that the release lacks is skipped, and an older copy of it in downloads_dir
// is removed, so the directory never holds a file the new SHA256SUMS does not vouch for. The
// releases before it stay in their own directories (GET /dl/{version}/{file}: machines still on
// one load their own base image during the rollout), the newest release_keep of them.
func (a *App) releaseFetch(ctx context.Context, args []string) int {
	cf := a.newFlags("release fetch", "[--version vX.Y.Z] [--repo owner/name] [--config serve.yaml] [--dir DIR] [--keep N]")
	version := cf.String("version", "", "release tag (default: this binary's version, or the latest release for a development build)")
	repo := cf.String("repo", "", "GitHub repository owner/name (default: serve.yaml release_repo, then the build's)")
	configPath := cf.String("config", server.DefaultConfigPath, "serve.yaml, for downloads_dir and release_repo")
	dir := cf.String("dir", "", "put the files here instead of the server's downloads_dir")
	keep := cf.Int("keep", 0, "releases to keep in the downloads dir, this one included (default: serve.yaml release_keep, else 3)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	explicit := false
	cf.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "config" })
	cfg, err := server.LoadConfig(*configPath, explicit)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *dir == "" {
		*dir = cfg.Downloads()
	}
	*repo = cfg.ReleaseRepoOr(*repo, ReleaseRepo)
	if *keep == 0 {
		*keep = cfg.ReleasesKept()
	}
	if *keep < 2 {
		// The current release and the one before: the machines not yet upgraded run that one.
		return a.usageErr(cf, "--keep %d (or serve.yaml release_keep): want at least 2", *keep)
	}
	if *repo == "" {
		return a.usageErr(cf, "no release repository known: pass --repo owner/name (or set release_repo in serve.yaml)")
	}
	if *version == "" && api.IsReleaseVersion(Version) {
		*version = Version
	}
	if _, err := a.LookPath("gh"); err != nil {
		return a.fail(cf.c, &api.Error{Code: "no_gh", Message: "the gh CLI is not installed",
			Next: "install gh (https://cli.github.com) and run `gh auth login`, or copy the release files into " + *dir + " yourself"})
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return a.fail(cf.c, err)
	}
	// A temporary directory inside the target, so the final renames stay on one file system.
	tmp, err := os.MkdirTemp(*dir, ".fetch-")
	if err != nil {
		return a.fail(cf.c, fmt.Errorf("%w (run as a user that can write %s, e.g. with sudo)", err, *dir))
	}
	defer os.RemoveAll(tmp)

	if *version == "" {
		// The latest release, by its tag: the version is recorded with the files (VERSION).
		out, err := a.System(ctx, "gh", "release", "view", "--repo", *repo, "--json", "tagName", "--jq", ".tagName")
		if err != nil {
			return a.fail(cf.c, &api.Error{Code: "gh_failed", Message: fmt.Sprintf("gh release view: %v: %s", err, strings.TrimSpace(string(out))),
				Next: "check `gh auth status` and that the repository has a release: gh release list --repo " + *repo})
		}
		*version = strings.TrimSpace(string(out))
	}
	if !api.IsReleaseVersion(*version) {
		return a.usageErr(cf, "--version %q: want a release tag such as v1.2.3", *version)
	}
	gh := []string{"release", "download", *version, "--repo", *repo, "--dir", tmp}
	for _, name := range api.DownloadFiles {
		gh = append(gh, "--pattern", name)
	}
	if !cf.c.json {
		fmt.Fprintf(a.Stdout, "Downloading %s of %s with gh ...\n", *version, *repo)
	}
	if out, err := a.System(ctx, "gh", gh...); err != nil {
		return a.fail(cf.c, &api.Error{Code: "gh_failed", Message: fmt.Sprintf("gh %s: %v: %s", strings.Join(gh, " "), err, strings.TrimSpace(string(out))),
			Next: "check `gh auth status` and that the release exists: gh release list --repo " + *repo})
	}
	key := a.ReleaseKey
	if key == "" {
		key = build.ReleaseSigningKey
	}
	if err := verifyRelease(tmp, key); err != nil {
		return a.fail(cf.c, err)
	}
	// The release that is current until now keeps its files, in its own directory (a downloads
	// dir from before kept releases has them only in the dir itself).
	// The release the server runs is never pruned: the one current until now (VERSION) and this
	// binary's (on the server host, the server's own, or the one it is about to run), whatever
	// their age; image keys follow it until the server restarts on a newer one.
	protect := []string{*version}
	if b, err := os.ReadFile(filepath.Join(*dir, api.VersionFile)); err == nil && api.IsReleaseVersion(strings.TrimSpace(string(b))) {
		protect = append(protect, strings.TrimSpace(string(b)))
	}
	if api.IsReleaseVersion(Version) {
		protect = append(protect, Version)
	}
	if err := keepCurrentRelease(*dir); err != nil {
		return a.fail(cf.c, err)
	}
	files := []string{}
	var skipped []string
	for _, name := range api.DownloadFiles {
		src := filepath.Join(tmp, name)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) && api.OptionalDownload(name) {
			skipped = append(skipped, name)
			continue
		}
		if err := os.Chmod(src, 0o644); err != nil {
			return a.fail(cf.c, err)
		}
		files = append(files, name)
	}
	rel := filepath.Join(*dir, *version)
	if err := replaceDir(tmp, rel); err != nil {
		return a.fail(cf.c, err)
	}
	// Then each file into the dir itself, the signature and SHA256SUMS last: a reader that sees
	// the new checksums also finds the new files.
	for _, name := range api.DownloadFiles {
		dst := filepath.Join(*dir, name)
		if !slices.Contains(files, name) {
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return a.fail(cf.c, err)
			}
			continue
		}
		if err := linkInto(filepath.Join(rel, name), dst); err != nil {
			return a.fail(cf.c, err)
		}
	}
	// The version goes last of all: machines upgrade to it (agent_upgrades) once it is there.
	if err := writeFileAtomic(filepath.Join(*dir, api.VersionFile), []byte(*version+"\n")); err != nil {
		return a.fail(cf.c, err)
	}
	pruned, err := pruneReleases(*dir, protect, *keep)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		out := map[string]any{"dir": *dir, "repo": *repo, "version": *version, "files": files, "kept": keptReleases(*dir)}
		if len(skipped) > 0 {
			out["skipped"] = skipped
		}
		if len(pruned) > 0 {
			out["pruned"] = pruned
		}
		a.printJSON(out)
		return 0
	}
	fmt.Fprintf(a.Stdout, "Verified and installed %s into %s.\n", strings.Join(files, ", "), *dir)
	if len(skipped) > 0 {
		fmt.Fprintf(a.Stdout, "Not in this release (optional): %s.\n", strings.Join(skipped, ", "))
	}
	fmt.Fprintf(a.Stdout, "Releases kept for machines not yet upgraded: %s.\n", strings.Join(keptReleases(*dir), ", "))
	if len(pruned) > 0 {
		fmt.Fprintf(a.Stdout, "Removed older releases: %s.\n", strings.Join(pruned, ", "))
	}
	fmt.Fprintln(a.Stdout, "Machines can now run the installer: pitlane machine invite")
	return 0
}

// verifyRelease checks that SHA256SUMS in dir is signed by key (SHA256SUMS.sig), and that dir
// holds every download file, each matching its line in SHA256SUMS. An optional file
// (api.OptionalDownload) may be missing; when present it must match like the others.
func verifyRelease(dir, key string) error {
	sumsPath := filepath.Join(dir, "SHA256SUMS")
	msg, err := os.ReadFile(sumsPath)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the release has no SHA256SUMS")
	}
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(sumsPath + ".sig")
	if errors.Is(err, os.ErrNotExist) {
		return &api.Error{Code: "unsigned_release", Message: "the release has no SHA256SUMS.sig: it is not signed",
			Next: "fetch a signed release (--version), or copy the files into the downloads dir yourself if you trust them"}
	}
	if err != nil {
		return err
	}
	sums, err := build.VerifiedSums(key, msg, sig)
	if err != nil {
		return &api.Error{Code: "bad_signature", Message: "SHA256SUMS of the release: " + err.Error(),
			Next: "do not use these files; check the release on GitHub"}
	}
	for _, name := range api.DownloadFiles {
		if name == "SHA256SUMS" || name == "SHA256SUMS.sig" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) && api.OptionalDownload(name) {
			continue
		}
		want, ok := sums[name]
		if !ok {
			return fmt.Errorf("SHA256SUMS of the release has no line for %s", name)
		}
		got, err := sha256File(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("release asset %s: %w", name, err)
		}
		if got != want {
			return fmt.Errorf("checksum mismatch for %s: SHA256SUMS says %s, the file is %s", name, want, got)
		}
	}
	return nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// keepCurrentRelease makes sure the release now current in dir (VERSION) has its own directory,
// dir/<version>/, holding (hard links to) its files: a downloads dir from before kept releases
// has them only in dir itself.
func keepCurrentRelease(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, api.VersionFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cur := strings.TrimSpace(string(b))
	if !api.IsReleaseVersion(cur) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, cur)); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".keep-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, name := range api.DownloadFiles {
		src := filepath.Join(dir, name)
		if st, err := os.Lstat(src); err != nil || !st.Mode().IsRegular() {
			continue
		}
		if err := linkInto(src, filepath.Join(tmp, name)); err != nil {
			return err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, cur))
}

// replaceDir puts directory src (made by os.MkdirTemp: 0700) in place of dst, readable by all.
func replaceDir(src, dst string) error {
	if err := os.Chmod(src, 0o755); err != nil {
		return err
	}
	old := ""
	if _, err := os.Stat(dst); err == nil {
		// The same release fetched again: its old directory goes once the new one is in place.
		if old, err = os.MkdirTemp(filepath.Dir(dst), ".old-"); err != nil {
			return err
		}
		defer os.RemoveAll(old)
		if err := os.Rename(dst, filepath.Join(old, "release")); err != nil {
			return err
		}
	}
	return os.Rename(src, dst)
}

// linkInto puts (a hard link to) src at dst, replacing what is there in one rename: the
// release's file is never half-written there. A file system without hard links gets a copy.
func linkInto(src, dst string) error {
	tmp := filepath.Join(filepath.Dir(dst), ".link-"+filepath.Base(dst))
	os.Remove(tmp)
	if err := os.Link(src, tmp); err != nil {
		if err := copyFile(src, tmp); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func writeFileAtomic(path string, b []byte) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".new")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// keptReleases lists the release directories of dir, newest first.
func keptReleases(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		if e.IsDir() && api.IsReleaseVersion(e.Name()) {
			out = append(out, e.Name())
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		c, _ := api.CompareVersions(b, a)
		return c
	})
	return out
}

// pruneReleases removes the release directories of dir beyond the newest keep, never one of
// protect (the new current release, the one before it, the server's own), which count first.
func pruneReleases(dir string, protect []string, keep int) ([]string, error) {
	kept := keptReleases(dir)
	n := 0
	for _, v := range kept {
		if slices.Contains(protect, v) {
			n++
		}
	}
	var pruned []string
	for _, v := range kept {
		if slices.Contains(protect, v) {
			continue
		}
		if n < keep {
			n++
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, v)); err != nil {
			return pruned, err
		}
		pruned = append(pruned, v)
	}
	return pruned, nil
}
