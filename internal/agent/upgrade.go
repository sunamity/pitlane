package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// upgradeCheck is how often a draining agent looks whether its jobs are done; upgradeSettle is
// how long it waits at least, for a lease poll that was open when the upgrade began to end.
var (
	upgradeCheck  = 2 * time.Second
	upgradeSettle = leaseWait + 5*time.Second
)

// upgradeRetry is how long an agent leaves a version that failed to install before trying it
// again (the server waits as long: api.UpgradeRetry).
var upgradeRetry = api.UpgradeRetry

// executable is this process's binary, symlinks resolved ("" when unknown).
func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return exe
}

// Reexec is the upgraded binary to start once Run returned ("" when none).
func (a *Agent) Reexec() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reexec
}

// upgradeStatus is what the agent reports about its upgrade (nil when none).
func (a *Agent) upgradeStatus() *api.UpgradeStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.upgrade == nil {
		return nil
	}
	u := *a.upgrade
	return &u
}

// learnUpgrade starts an upgrade the server asked for (machine.stats): unless one is under way,
// this version failed before, or this agent runs it or a newer one already.
func (a *Agent) learnUpgrade(ctx context.Context, u *api.AgentUpgrade) {
	if u == nil {
		return
	}
	if cmp, ok := api.CompareVersions(u.Version, Version); !ok || cmp <= 0 {
		return
	}
	a.mu.Lock()
	if failed, ok := a.failedUp[u.Version]; (ok && time.Since(failed) < upgradeRetry) || (a.upgrade != nil && a.upgrade.State != api.UpgradeFailed) {
		a.mu.Unlock()
		return
	}
	a.upgrade = &api.UpgradeStatus{Version: u.Version, State: api.UpgradeDraining}
	a.upgradeStart = time.Now()
	n := len(a.running)
	a.mu.Unlock()
	a.logf("upgrading to %s: no new jobs; waiting for %d running job(s)", u.Version, n)
	go a.runUpgrade(ctx, u.Version)
}

// runUpgrade waits for the running jobs, installs the release's binary and ends Run, after which
// Main starts it. A lease poll still open when the upgrade began may hand out one more job: the
// agent waits for that poll to end too. On failure the agent takes jobs again and reports the
// error; it tries this version again after upgradeRetry.
func (a *Agent) runUpgrade(ctx context.Context, version string) {
	for {
		a.mu.Lock()
		idle := len(a.running) == 0 && time.Since(a.upgradeStart) > upgradeSettle
		a.mu.Unlock()
		if idle {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(upgradeCheck):
		}
	}
	a.setUpgrade(version, api.UpgradeInstalling, "")
	exe, err := a.installRelease(ctx, version)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		a.logf("upgrade to %s failed: %v; taking jobs again", version, err)
		a.mu.Lock()
		if a.failedUp == nil {
			a.failedUp = map[string]time.Time{}
		}
		a.failedUp[version] = time.Now()
		a.mu.Unlock()
		a.setUpgrade(version, api.UpgradeFailed, err.Error())
		a.signal()
		return
	}
	a.mu.Lock()
	a.reexec = exe
	stop := a.stopRun
	a.mu.Unlock()
	if stop == nil {
		a.logf("installed %s as %s; restart the agent to run it", version, exe)
		return
	}
	a.logf("installed %s as %s; restarting", version, exe)
	stop()
	a.signal()
}

func (a *Agent) setUpgrade(version, state, msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.upgrade = &api.UpgradeStatus{Version: version, State: state, Error: msg}
}

// installRelease downloads this platform's binary of the server's release, checks it against the
// signed SHA256SUMS and that it is version, and puts it in place of the agent's own binary.
func (a *Agent) installRelease(ctx context.Context, version string) (string, error) {
	a.mu.Lock()
	exe := a.exe
	a.mu.Unlock()
	if exe == "" {
		return "", fmt.Errorf("cannot tell where this agent's binary is")
	}
	file := api.BinaryFile(runtime.GOOS, runtime.GOARCH)
	bl := a.baseLoader(a.logf)
	want, err := bl.verifiedSum(ctx, file)
	if err != nil {
		return "", err
	}
	if want == "" {
		return "", fmt.Errorf("the server's release has no %s", file)
	}
	resp, err := bl.open(ctx, "GET", file)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".pitlane-upgrade-*")
	if err != nil {
		return "", fmt.Errorf("cannot write next to %s (%v): run the machine installer again as a user that can", exe, err)
	}
	defer os.Remove(tmp.Name()) // gone once renamed
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("download %s: %w", file, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("%s from the server does not match the release's SHA256SUMS (%s, want %s)", file, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return "", err
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, tmp.Name(), "version").Output()
	if f := strings.Fields(string(out)); err != nil || len(f) < 2 || f[1] != version {
		return "", fmt.Errorf("the server's %s says %q (%v), not %s: its release files and VERSION disagree; on the server: pitlane release fetch", file, strings.TrimSpace(string(out)), err, version)
	}
	if err := os.Rename(tmp.Name(), exe); err != nil {
		return "", fmt.Errorf("replace %s: %w", exe, err)
	}
	return exe, nil
}
