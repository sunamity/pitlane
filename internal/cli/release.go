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
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/server"
)

func (a *App) cmdRelease(ctx context.Context, args []string) int {
	const usage = "Usage: pitlane release next [--project P]\n       pitlane release fetch [--version vX.Y.Z] [--repo owner/name] [--config serve.yaml] [--dir DIR]"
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
// only then moves them into the server's downloads_dir, where GET /dl/{file} serves them and GET
// /install.sh serves the release's installer. An optional file (the macOS app) that the release
// lacks is skipped, and an older copy of it in downloads_dir is removed, so the directory never
// holds a file the new SHA256SUMS does not vouch for.
func (a *App) releaseFetch(ctx context.Context, args []string) int {
	cf := a.newFlags("release fetch", "[--version vX.Y.Z] [--repo owner/name] [--config serve.yaml] [--dir DIR]")
	version := cf.String("version", "", "release tag (default: this binary's version, or the latest release for a development build)")
	repo := cf.String("repo", "", "GitHub repository owner/name (default: serve.yaml release_repo, then the build's)")
	configPath := cf.String("config", server.DefaultConfigPath, "serve.yaml, for downloads_dir and release_repo")
	dir := cf.String("dir", "", "put the files here instead of the server's downloads_dir")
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
	// The signature and SHA256SUMS go last: a reader that sees the new checksums also finds the
	// new files.
	files := []string{}
	var skipped []string
	for _, name := range api.DownloadFiles {
		src := filepath.Join(tmp, name)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) && api.OptionalDownload(name) {
			skipped = append(skipped, name)
			if err := os.Remove(filepath.Join(*dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return a.fail(cf.c, err)
			}
			continue
		}
		if err := os.Chmod(src, 0o644); err != nil {
			return a.fail(cf.c, err)
		}
		if err := os.Rename(src, filepath.Join(*dir, name)); err != nil {
			return a.fail(cf.c, err)
		}
		files = append(files, name)
	}
	// The version goes last of all: machines upgrade to it (agent_upgrades) once it is there.
	if err := os.WriteFile(filepath.Join(tmp, api.VersionFile), []byte(*version+"\n"), 0o644); err != nil {
		return a.fail(cf.c, err)
	}
	if err := os.Rename(filepath.Join(tmp, api.VersionFile), filepath.Join(*dir, api.VersionFile)); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		out := map[string]any{"dir": *dir, "repo": *repo, "version": *version, "files": files}
		if len(skipped) > 0 {
			out["skipped"] = skipped
		}
		a.printJSON(out)
		return 0
	}
	fmt.Fprintf(a.Stdout, "Verified and installed %s into %s.\n", strings.Join(files, ", "), *dir)
	if len(skipped) > 0 {
		fmt.Fprintf(a.Stdout, "Not in this release (optional): %s.\n", strings.Join(skipped, ", "))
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
