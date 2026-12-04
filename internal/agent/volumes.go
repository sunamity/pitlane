package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/sunamity/pitlane/internal/docker"
)

// Mirror and cache volumes persist across jobs. The agent removes the ones no job has used for
// volume_retention. When each was last used is kept in a state file in the work dir (not in
// labels, which cannot change after creation). Pruning runs only while no job runs and none can
// start (from the poll loop, or at startup), because the runtime would silently re-create a
// volume a starting job mounts, without labels, if it vanished in between.

const (
	volumeStateFile = "volumes.json"
	pruneEvery      = time.Hour
)

func (a *Agent) volumeStatePath() string { return filepath.Join(a.cfg.WorkDir, volumeStateFile) }

// loadVolumeState reads volume name -> last use. A missing or broken file is empty.
func (a *Agent) loadVolumeState() map[string]time.Time {
	m := map[string]time.Time{}
	if b, err := os.ReadFile(a.volumeStatePath()); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func (a *Agent) saveVolumeState(m map[string]time.Time) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(a.cfg.WorkDir, ".volumes-*.json")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), a.volumeStatePath())
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// touchVolumes records that a job uses these volumes now.
func (a *Agent) touchVolumes(names ...string) {
	a.volMu.Lock()
	defer a.volMu.Unlock()
	m := a.loadVolumeState()
	now := time.Now().UTC()
	for _, n := range names {
		m[n] = now
	}
	if err := a.saveVolumeState(m); err != nil {
		a.logf("volume state: %v", err)
	}
}

// staleVolumes decides which persistent volumes to remove: those whose last use is retention or
// longer ago. A volume missing from the state (created before it existed, or the file was lost)
// counts as used now. It returns the names to remove and the state to keep.
func staleVolumes(vols []docker.Volume, state map[string]time.Time, now time.Time, retention time.Duration) ([]string, map[string]time.Time) {
	next := map[string]time.Time{}
	var remove []string
	for _, v := range vols {
		last, ok := state[v.Name]
		switch {
		case !ok:
			next[v.Name] = now
		case retention > 0 && now.Sub(last) >= retention:
			remove = append(remove, v.Name)
		default:
			next[v.Name] = last
		}
	}
	return remove, next
}

// pruneVolumes removes this install's mirror and cache volumes unused for volume_retention. The
// caller guarantees that no job runs or starts meanwhile.
func (a *Agent) pruneVolumes(ctx context.Context, now time.Time) {
	retention := a.cfg.volumeRetention()
	a.mu.Lock()
	a.lastPrune = now
	a.mu.Unlock()
	if retention == 0 {
		return
	}
	var vols []docker.Volume
	sels := map[string]docker.Selector{}
	for _, kind := range []string{LabelMirror, LabelCache} {
		sel := a.owned().With(kind, "1")
		vs, err := a.dk.VolumeList(ctx, sel)
		if err != nil {
			a.logf("volume prune: list: %v", err)
			return
		}
		for _, v := range vs {
			sels[v.Name] = sel
		}
		vols = append(vols, vs...)
	}
	a.volMu.Lock()
	defer a.volMu.Unlock()
	remove, next := staleVolumes(vols, a.loadVolumeState(), now, retention)
	removed := 0
	for _, name := range remove {
		if err := removeVolume(ctx, a.dk, sels[name], name); err != nil {
			a.logf("volume prune: remove %s: %v", name, err)
			next[name] = now // try again after another retention period
			continue
		}
		removed++
	}
	if err := a.saveVolumeState(next); err != nil {
		a.logf("volume state: %v", err)
	}
	if removed > 0 {
		a.logf("removed %d mirror/cache volume(s) unused for %s", removed, retention)
	}
}

// pruneDue reports whether the hourly volume prune is due.
func (a *Agent) pruneDue(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Sub(a.lastPrune) >= pruneEvery
}
