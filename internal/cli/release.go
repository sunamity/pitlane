package cli

import (
	"bufio"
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
// /install.sh serves the release's installer.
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

	gh := []string{"release", "download"}
	if *version != "" {
		gh = append(gh, *version)
	}
	gh = append(gh, "--repo", *repo, "--dir", tmp)
	for _, name := range api.DownloadFiles {
		gh = append(gh, "--pattern", name)
	}
	if !cf.c.json {
		what := *version
		if what == "" {
			what = "the latest release"
		}
		fmt.Fprintf(a.Stdout, "Downloading %s of %s with gh ...\n", what, *repo)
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
	for _, name := range api.DownloadFiles {
		if err := os.Chmod(filepath.Join(tmp, name), 0o644); err != nil {
			return a.fail(cf.c, err)
		}
		if err := os.Rename(filepath.Join(tmp, name), filepath.Join(*dir, name)); err != nil {
			return a.fail(cf.c, err)
		}
	}
	if cf.c.json {
		a.printJSON(map[string]any{"dir": *dir, "repo": *repo, "version": *version, "files": api.DownloadFiles})
		return 0
	}
	fmt.Fprintf(a.Stdout, "Verified and installed %s into %s.\nMachines can now run the installer: pitlane machine invite\n", strings.Join(api.DownloadFiles, ", "), *dir)
	return 0
}

// verifyRelease checks that SHA256SUMS in dir is signed by key (SHA256SUMS.sig), and that dir
// holds every download file, each matching its line in SHA256SUMS.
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
	if err := build.VerifySSHSig(key, build.ReleaseNamespace, msg, sig); err != nil {
		return &api.Error{Code: "bad_signature", Message: "SHA256SUMS of the release: " + err.Error(),
			Next: "do not use these files; check the release on GitHub"}
	}
	sums, err := readSums(sumsPath)
	if err != nil {
		return err
	}
	for _, name := range api.DownloadFiles {
		if name == "SHA256SUMS" || name == "SHA256SUMS.sig" {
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

// readSums parses `sha256sum` output: "<hex>  <name>" (or "<hex> *<name>" in binary mode).
func readSums(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sums := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		sums[strings.TrimPrefix(fields[1], "*")] = strings.ToLower(fields[0])
	}
	return sums, sc.Err()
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
