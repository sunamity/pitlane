package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/server"
)

// cmdUpgrade upgrades the server host: it fetches and verifies a release (release fetch), puts
// the release's binary for this host in place of this one and restarts the server's service.
// The machines then upgrade one by one (agent_upgrades) without stopping the queue; the server
// offers them no release newer than its own, so none starts before the server runs it.
func (a *App) cmdUpgrade(ctx context.Context, args []string) int {
	cf := a.newFlags("upgrade", "[--version vX.Y.Z] [--config serve.yaml] [--no-restart] [--install-to PATH]   (on the server host, as root)")
	version := cf.String("version", "", "release tag (default: the latest release)")
	configPath := cf.String("config", server.DefaultConfigPath, "serve.yaml, for downloads_dir and release_repo")
	repo := cf.String("repo", "", "GitHub repository owner/name (default: serve.yaml release_repo, then the build's)")
	noRestart := cf.Bool("no-restart", false, "install the binary but leave the server running the old one")
	installTo := cf.String("install-to", "", "install the binary here (default: this pitlane binary)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	explicit := false
	cf.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "config" })
	cfg, err := server.LoadConfig(*configPath, explicit)
	if err != nil {
		return a.fail(cf.c, err)
	}
	fetch := []string{"--config", *configPath}
	if *version != "" {
		fetch = append(fetch, "--version", *version)
	}
	if *repo != "" {
		fetch = append(fetch, "--repo", *repo)
	}
	if code := a.releaseFetch(ctx, fetch); code != 0 {
		return code
	}
	dir := cfg.Downloads()
	b, err := os.ReadFile(filepath.Join(dir, api.VersionFile))
	if err != nil {
		return a.fail(cf.c, err)
	}
	v := strings.TrimSpace(string(b))
	exe := *installTo
	if exe == "" {
		if exe, err = os.Executable(); err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err != nil {
			return a.fail(cf.c, err)
		}
	}
	if err := a.installBinary(ctx, filepath.Join(dir, api.BinaryFile(runtime.GOOS, runtime.GOARCH)), exe, v); err != nil {
		return a.fail(cf.c, err)
	}
	fmt.Fprintf(a.Stdout, "Installed %s as %s.\n", v, exe)
	if *noRestart {
		fmt.Fprintln(a.Stdout, "Restart the server to run it (sudo systemctl restart pitlane).")
		return 0
	}
	if _, err := a.System(ctx, "systemctl", "is-active", "--quiet", "pitlane"); err != nil {
		fmt.Fprintln(a.Stdout, "No active pitlane service here: restart the server yourself to run it.")
		return 0
	}
	// A restart takes a moment, well within the lease TTL: running jobs carry on.
	if out, err := a.System(ctx, "systemctl", "restart", "pitlane"); err != nil {
		return a.fail(cf.c, fmt.Errorf("systemctl restart pitlane: %v: %s", err, strings.TrimSpace(string(out))))
	}
	fmt.Fprintf(a.Stdout, "Restarted the server. Machines now upgrade to %s one at a time as their jobs finish (pitlane machines shows them; settings agent_upgrades, upgrade_parallel).\n", v)
	return 0
}

// installBinary copies src over dst through a file next to dst, after checking that it runs and
// says it is version.
func (a *App) installBinary(ctx context.Context, src, dst, version string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".pitlane-upgrade-*")
	if err != nil {
		return fmt.Errorf("%w (run as a user that can write %s, e.g. with sudo)", err, filepath.Dir(dst))
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err != nil {
		return err
	}
	out, err := a.System(ctx, tmp.Name(), "version")
	if f := strings.Fields(string(out)); err != nil || len(f) < 2 || f[1] != version {
		return fmt.Errorf("%s says %q (%v), not %s", src, strings.TrimSpace(string(out)), err, version)
	}
	return os.Rename(tmp.Name(), dst)
}
