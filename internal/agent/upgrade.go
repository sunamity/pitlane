package agent

import (
	"cmp"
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

// upgradeCheck is how often a draining agent looks whether it is idle.
var upgradeCheck = 2 * time.Second

// upgradeRetry is how long an agent leaves a version that failed before trying it again (the
// server waits as long: api.UpgradeRetry).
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

// draining reports whether the agent takes no new jobs for an upgrade (a.mu held).
func (a *Agent) draining() bool {
	return a.upgrade != nil && (a.upgrade.State == api.UpgradeDraining || a.upgrade.State == api.UpgradeInstalling)
}

// errUpgrading hands a job back before its command ran because this machine is upgrading and
// cannot get what the job needs on its current release (the base image its image key names):
// the job reports yielded, goes back to the queue without counting as an attempt, and runs on
// another machine, or on this one once it runs the new release.
type errUpgrading struct{ why string }

func (e errUpgrading) Error() string {
	return e.why + "; this machine is upgrading, so the job goes back to the queue (another machine, or this one once upgraded, runs it)"
}

// awaitDrain waits up to offer for the server to ask for an upgrade (it does at the agent's next
// host report, when agent_upgrades is on and it is this machine's turn), then while the agent
// downloads it, and reports whether it drains for one (or installs it) at the end: a job that
// cannot run before the upgrade goes back to the queue then, instead of holding the drain. False
// when no upgrade came within offer, or one ended without a drain.
func (a *Agent) awaitDrain(ctx context.Context, offer time.Duration) bool {
	deadline := time.Now().Add(offer)
	for {
		a.mu.Lock()
		state := ""
		if a.upgrade != nil {
			state = a.upgrade.State
		}
		a.mu.Unlock()
		switch state {
		case api.UpgradeDraining, api.UpgradeInstalling:
			return true
		case api.UpgradeDownloading:
		case "":
			if time.Now().After(deadline) {
				return false
			}
		default:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(upgradeCheck / 4):
		}
	}
}

// upgradeOfferWait is how long a job this machine's release cannot run waits for the server to
// ask for an upgrade: two host reports.
func (a *Agent) upgradeOfferWait() time.Duration {
	if a.offerWait > 0 {
		return a.offerWait
	}
	return 2 * cmp.Or(a.hostEvery, api.HostStatsInterval)
}

// beginLease marks a lease poll open, unless the agent drains for an upgrade; endLease closes
// it once a job it handed out is registered in running. An upgrade restarts only while no poll
// is open and nothing runs, so no job is handed out just before the restart.
func (a *Agent) beginLease() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.draining() {
		return false
	}
	a.leasing = true
	return true
}

func (a *Agent) endLease() {
	a.mu.Lock()
	a.leasing = false
	a.mu.Unlock()
}

// learnUpgrade follows the server's answer to machine.stats: it starts the upgrade asked for
// (unless this version failed within upgradeRetry, or this agent runs it or a newer one), and
// cancels one still downloading or draining that the server no longer asks for
// (agent_upgrades off, or another release).
func (a *Agent) learnUpgrade(ctx context.Context, u *api.AgentUpgrade) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.upgrade
	busy := cur != nil && (cur.State == api.UpgradeDownloading || cur.State == api.UpgradeDraining)
	newer := false
	if u != nil {
		cmp, ok := api.CompareVersions(u.Version, Version)
		newer = ok && cmp > 0
	}
	if busy && (!newer || u.Version != cur.Version) {
		a.logf("upgrade to %s cancelled: the server no longer asks for it; taking jobs again", cur.Version)
		a.upCancel()
		a.upgrade = nil
		a.signal()
		busy = false
	}
	if !newer || busy || (cur != nil && cur.State == api.UpgradeInstalling) {
		return
	}
	if failed, ok := a.failedUp[u.Version]; ok && time.Since(failed) < upgradeRetry {
		return
	}
	uctx, cancel := context.WithCancel(ctx)
	a.upCancel = cancel
	a.upgrade = &api.UpgradeStatus{Version: u.Version, State: api.UpgradeDownloading}
	a.logf("upgrading to %s: downloading it", u.Version)
	a.upDone.Add(1)
	go func() {
		defer a.upDone.Done()
		a.runUpgrade(uctx, u.Version)
	}()
}

// runUpgrade downloads and checks the release's binary while jobs still run, then drains: no new
// jobs, and once nothing runs and no lease poll is open it reports that it installs, swaps its
// binary and ends Run, after which Main starts the new one. On failure the agent takes jobs again,
// reports the error and tries this version again after upgradeRetry.
func (a *Agent) runUpgrade(ctx context.Context, version string) {
	exe, staged, err := a.stageRelease(ctx, version)
	if staged != "" {
		defer os.Remove(staged) // gone once renamed
	}
	if err != nil {
		if ctx.Err() == nil {
			a.failUpgrade(version, err)
		}
		return
	}
	if !a.advance(ctx, version, api.UpgradeDraining) {
		return
	}
	a.mu.Lock()
	n := len(a.running)
	a.mu.Unlock()
	a.logf("upgrading to %s: no new jobs; waiting for %d running job(s)", version, n)
	for {
		a.mu.Lock()
		idle := len(a.running) == 0 && !a.leasing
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
	if !a.advance(ctx, version, api.UpgradeInstalling) {
		return
	}
	// The server learns it now, not at the next report: from here the machine keeps its turn in
	// the rollout until it runs the new version.
	a.reportUpgrade(ctx)
	if err := os.Rename(staged, exe); err != nil {
		a.failUpgrade(version, fmt.Errorf("replace %s: %w", exe, err))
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

// advance moves the upgrade to state unless it was cancelled meanwhile.
func (a *Agent) advance(ctx context.Context, version, state string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || a.upgrade == nil || a.upgrade.Version != version {
		return false
	}
	a.upgrade = &api.UpgradeStatus{Version: version, State: state}
	return true
}

func (a *Agent) failUpgrade(version string, err error) {
	a.logf("upgrade to %s failed: %v; taking jobs again", version, err)
	a.mu.Lock()
	if a.failedUp == nil {
		a.failedUp = map[string]time.Time{}
	}
	a.failedUp[version] = time.Now()
	a.upgrade = &api.UpgradeStatus{Version: version, State: api.UpgradeFailed, Error: err.Error()}
	a.mu.Unlock()
	a.signal()
}

// reportUpgrade sends the upgrade's state to the server now, without host numbers (best effort).
func (a *Agent) reportUpgrade(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// What the regular reports say too: without it the server would take the machine for
	// healthy and available until the next one.
	h := api.HostStats{AgentVersion: Version, Upgrade: a.upgradeStatus(), Availability: a.availabilityStatus(),
		RuntimeError: a.runtimeSickness()}
	if _, err := a.mc.Stats(ctx, h); err != nil {
		a.logf("upgrade: telling the server: %v", err)
	}
}

// stageRelease downloads this platform's binary of the server's release next to the agent's own,
// checks it against the signed SHA256SUMS and that it is version, and returns both paths: the
// staged file is renamed over exe to install it.
func (a *Agent) stageRelease(ctx context.Context, version string) (exe, staged string, err error) {
	a.mu.Lock()
	exe = a.exe
	a.mu.Unlock()
	if exe == "" {
		return "", "", fmt.Errorf("cannot tell where this agent's binary is")
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".pitlane-upgrade-*")
	if err != nil {
		return exe, "", fmt.Errorf("cannot write next to %s (%v): run the machine installer again so the agent can replace its binary", exe, err)
	}
	staged = tmp.Name()
	defer tmp.Close()
	file := api.BinaryFile(runtime.GOOS, runtime.GOARCH)
	bl := a.baseLoader(a.logf)
	path, want, err := bl.releaseFile(ctx, version, file)
	if err != nil {
		return exe, staged, err
	}
	if want == "" {
		return exe, staged, fmt.Errorf("the server's release has no %s", file)
	}
	resp, err := bl.open(ctx, "GET", path)
	if err != nil {
		return exe, staged, err
	}
	defer resp.Body.Close()
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return exe, staged, fmt.Errorf("download %s: %w", file, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return exe, staged, fmt.Errorf("%s from the server does not match the release's SHA256SUMS (%s, want %s)", file, got, want)
	}
	if err := os.Chmod(staged, 0o755); err != nil {
		return exe, staged, err
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, staged, "version").Output()
	if f := strings.Fields(string(out)); err != nil || len(f) < 2 || f[1] != version {
		return exe, staged, fmt.Errorf("the server's %s says %q (%v), not %s: its release files and VERSION disagree; on the server: pitlane release fetch", file, strings.TrimSpace(string(out)), err, version)
	}
	return exe, staged, nil
}
