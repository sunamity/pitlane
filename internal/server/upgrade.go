package server

import (
	"context"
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
	// failed is "org/machine" -> the release its upgrade to failed (UpgradeFailed), apart from
	// mu: the store asks upgradeComingFor while it holds the database, and upgradeFor holds mu
	// while it calls the store.
	failed sync.Map
}

type rolloutEntry struct {
	api.MachineUpgrade
	seen time.Time
}

// releaseVersion is the version of the release files in downloads_dir, "" when unknown or newer
// than the server's own.
func (s *Server) releaseVersion() string {
	v := s.downloadsVersion()
	if v == "" {
		return ""
	}
	// Machines never run ahead of the server: files fetched before the server itself was
	// upgraded (pitlane upgrade restarts it last) wait until it runs them.
	if cmp, ok := api.CompareVersions(v, s.opts.Version); ok && cmp > 0 {
		return ""
	}
	return v
}

// upgradeComing reports whether a machine on version will be upgraded to the server's release:
// upgradeComingFor, and agent_upgrades is on (it may still wait for its turn).
func (s *Server) upgradeComing(ctx context.Context, org, machine, version string) bool {
	if !s.upgradeComingFor(org, machine, version) {
		return false
	}
	set, err := s.store.Settings(ctx, org)
	return err == nil && set.AgentUpgrades == "on"
}

// upgradeComingFor is the store's UpgradeComingFunc: a release is known that the server runs
// (releaseVersion: none while the fetched one is newer than the server), it is newer than
// version, and the machine's upgrade to it has not failed (it would be tried again only after
// api.UpgradeRetry, and may fail again). It never calls the store.
func (s *Server) upgradeComingFor(org, machine, version string) bool {
	target := s.releaseVersion()
	if c, ok := api.CompareVersions(target, version); target == "" || !ok || c <= 0 {
		return false
	}
	if v, ok := s.rollout.failed.Load(org + "/" + machine); ok && v == target {
		return false
	}
	return true
}

// upgradeFor decides whether the reporting machine upgrades now, given its report, and records
// where it is. At most upgrade_parallel machines download, drain or install at once; a machine
// that failed is not asked again for the same version within api.UpgradeRetry, and one that
// installed but never reported the new version holds its turn, halting the rollout.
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
		r.failed.Delete(key)
		return nil
	}
	defer func() { // what upgradeComingFor reads
		if e := r.m[key]; e != nil && e.State == api.UpgradeFailed {
			r.failed.Store(key, e.Version)
		} else {
			r.failed.Delete(key)
		}
	}()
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
	case api.UpgradeInstalling:
		return &api.AgentUpgrade{Version: target} // past the point of no return
	case api.UpgradeDownloading, api.UpgradeDraining:
		if err == nil && set.AgentUpgrades != "on" {
			e.State, e.Since, e.Error = api.UpgradeWaiting, now, "" // the agent cancels and takes jobs again
			return nil
		}
		return &api.AgentUpgrade{Version: target}
	}
	if err != nil || set.AgentUpgrades != "on" {
		return nil
	}
	busy := 0
	for k, o := range r.m {
		if k == key || !strings.HasPrefix(k, org+"/") || o.Version != target {
			continue
		}
		switch {
		case o.State == api.UpgradeInstalling:
			// It swapped its binary and has not come back on the new version: the release may not
			// start, so the rollout waits here (also when it no longer reports at all).
			busy++
		case (o.State == api.UpgradeDownloading || o.State == api.UpgradeDraining) && now.Sub(o.seen) < upgradeStale:
			busy++
		}
	}
	if busy >= max(set.UpgradeParallel, 1) {
		return nil
	}
	e.State, e.Since, e.Error = api.UpgradeDownloading, now, ""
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
