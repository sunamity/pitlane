package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// upgradeStale is how long a machine that stopped reporting keeps its rollout slot.
const upgradeStale = 4 * api.HostStatsInterval

// rollout tracks the machines upgrading to the server's release (api.MachineUpgrade), in memory:
// after a restart, an agent that is upgrading says so in its next report and keeps its slot.
type rollout struct {
	mu sync.Mutex
	m  map[string]*rolloutEntry // "org/machine"
}

type rolloutEntry struct {
	api.MachineUpgrade
	seen time.Time
}

// releaseVersion is the version of the release files in downloads_dir, "" when unknown.
func (s *Server) releaseVersion() string {
	if s.opts.DownloadsDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.opts.DownloadsDir, api.VersionFile))
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(b))
	if !api.IsReleaseVersion(v) {
		return ""
	}
	return v
}

// upgradeFor decides whether the reporting machine upgrades now, given its report, and records
// where it is. At most upgrade_parallel machines drain or install at once; a machine that failed
// is not asked again for the same version.
func (s *Server) upgradeFor(ctx context.Context, org, machine string, h api.HostStats) *api.AgentUpgrade {
	key := org + "/" + machine
	now := s.now()
	r := &s.rollout
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*rolloutEntry{}
	}
	target := s.releaseVersion()
	cmp, ok := api.CompareVersions(target, h.AgentVersion)
	if target == "" || !ok || cmp <= 0 {
		delete(r.m, key) // up to date, a development build, or no release known
		return nil
	}
	set, err := s.store.Settings(ctx, org)
	e := r.m[key]
	if e == nil || e.Version != target {
		e = &rolloutEntry{MachineUpgrade: api.MachineUpgrade{Version: target, State: api.UpgradeWaiting, Since: now}}
		r.m[key] = e
	}
	e.seen = now
	if u := h.Upgrade; u != nil && u.Version == target {
		// The agent knows best: it may be upgrading since before a server restart, or have failed.
		if e.State != u.State {
			e.State, e.Since = u.State, now
		}
		e.Error = u.Error
	}
	switch e.State {
	case api.UpgradeFailed:
		if now.Sub(e.Since) < api.UpgradeRetry {
			return nil
		}
	case api.UpgradeDraining, api.UpgradeInstalling:
		return &api.AgentUpgrade{Version: target}
	}
	if err != nil || set.AgentUpgrades != "on" {
		return nil
	}
	busy := 0
	for k, o := range r.m {
		if k != key && strings.HasPrefix(k, org+"/") && o.Version == target && now.Sub(o.seen) < upgradeStale &&
			(o.State == api.UpgradeDraining || o.State == api.UpgradeInstalling) {
			busy++
		}
	}
	if busy >= max(set.UpgradeParallel, 1) {
		return nil
	}
	e.State, e.Since, e.Error = api.UpgradeDraining, now, ""
	return &api.AgentUpgrade{Version: target}
}

// machineUpgrade is the machine's rollout entry, for machines.list.
func (s *Server) machineUpgrade(org, machine string) *api.MachineUpgrade {
	s.rollout.mu.Lock()
	defer s.rollout.mu.Unlock()
	e := s.rollout.m[org+"/"+machine]
	if e == nil {
		return nil
	}
	u := e.MachineUpgrade
	return &u
}
