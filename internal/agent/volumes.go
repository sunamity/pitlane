package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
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
	// pruneLowEvery is how often the prune runs while the disk jobs fill is below min_free_disk,
	// and lowRetention how long a volume or image may then stay unused.
	pruneLowEvery = 10 * time.Minute
	lowRetention  = 24 * time.Hour
)

// pruneRetention is how long Pitlane's volumes and images stay unused: volume_retention (0:
// forever), but no more than lowRetention while the disk is below min_free_disk.
func pruneRetention(configured time.Duration, low bool) time.Duration {
	if low && (configured == 0 || configured > lowRetention) {
		return lowRetention
	}
	return configured
}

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

// imageStatePrefix marks the entries of images in the volume state: built and loaded images in
// Pitlane's namespace (pitlane.local/…) are kept, and pruned, the same way.
const imageStatePrefix = "image:"

// touchImages records that a job uses these images (tags) now.
func (a *Agent) touchImages(tags ...string) {
	names := make([]string, len(tags))
	for i, t := range tags {
		names[i] = imageStatePrefix + t
	}
	a.touchVolumes(names...)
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

// pruneVolumes removes this install's mirror and cache volumes and its images unused for
// volume_retention, or for a day while the disk is low (pruneRetention). The caller guarantees
// that no job runs or starts meanwhile.
func (a *Agent) pruneVolumes(ctx context.Context, now time.Time) {
	a.mu.Lock()
	a.lastPrune = now
	retention := pruneRetention(a.cfg.volumeRetention(), a.diskLow)
	a.mu.Unlock()
	if retention == 0 {
		return
	}
	a.pruneBases(ctx)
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
	// Images in Pitlane's namespace, by exact tag, alongside: unused as long, they go too.
	tags, err := a.dk.OwnedImageTags(ctx, LabelImage)
	if err != nil {
		a.logf("image prune: list: %v", err)
		return
	}
	for _, t := range tags {
		vols = append(vols, docker.Volume{Name: imageStatePrefix + t})
	}
	a.volMu.Lock()
	defer a.volMu.Unlock()
	remove, next := staleVolumes(vols, a.loadVolumeState(), now, retention)
	removed := 0
	for _, name := range remove {
		if tag, ok := strings.CutPrefix(name, imageStatePrefix); ok {
			if err := a.dk.ImageUntag(ctx, a.owned(), tag); err != nil {
				a.logf("image prune: remove %s: %v", tag, err)
				next[name] = now
				continue
			}
			removed++
			continue
		}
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
		a.logf("removed %d mirror/cache volume(s) and image(s) unused for %s", removed, retention)
	}
}

// pruneBases removes the base images of releases older than this agent's (pitlane-base:<release>,
// loaded for an earlier release's jobs): this agent never runs them again, and each takes a few
// hundred MiB. Its own base image, any other tag (latest, a development build's) and newer
// releases' (another agent on the same runtime, mid-upgrade) stay. A development build of a
// release counts as that release; "dev" removes none.
func (a *Agent) pruneBases(ctx context.Context) {
	refs, err := a.dk.ImageRefs(ctx, api.BaseImageRepo)
	if err != nil {
		a.logf("base image prune: list: %v", err)
		return
	}
	var removed []string
	for _, ref := range staleBases(refs, a.cfg.HelperImage, Version) {
		if err := a.dk.BaseUntag(ctx, a.owned(), ref); err != nil {
			a.logf("base image prune: remove %s: %v", ref, err)
			continue
		}
		removed = append(removed, ref)
	}
	if len(removed) > 0 {
		a.logf("removed the base image(s) of older releases: %s", strings.Join(removed, ", "))
	}
}

// staleBases picks, of refs (pitlane-base tags), those of a release older than version, never keep.
func staleBases(refs []string, keep, version string) []string {
	var out []string
	for _, ref := range refs {
		_, tag := docker.SplitRef(ref)
		if ref == keep || !api.IsReleaseVersion(tag) {
			continue
		}
		if c, ok := api.CompareVersions(tag, version); ok && c < 0 {
			out = append(out, ref)
		}
	}
	return out
}

// pruneDue reports whether the volume prune is due: hourly, or every pruneLowEvery while the
// disk is low (low reports that).
func (a *Agent) pruneDue(now time.Time) (due, low bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	since := now.Sub(a.lastPrune)
	return since >= pruneEvery || a.diskLow && since >= pruneLowEvery, a.diskLow
}

// learnDisk keeps whether the disk jobs fill has less free than min_free_disk (the server's
// floor, 0: off) by the sample h the server took.
func (a *Agent) learnDisk(h api.HostStats, floor int64) {
	low := floor > 0 && h.DiskFree != nil && *h.DiskFree < floor
	a.mu.Lock()
	was := a.diskLow
	a.diskLow = low
	a.mu.Unlock()
	if low && !was {
		a.logf("the disk for jobs has %s free, less than min_free_disk %s: the server gives this machine no new jobs; removing Pitlane's volumes and images unused for a day",
			api.FormatMem(*h.DiskFree), api.FormatMem(floor))
	}
}

// diskPruned asks for the disk to be measured again and reported soon, after a prune for it.
func (a *Agent) diskPruned() {
	a.remeasure.Store(true)
	select {
	case a.statsWake <- struct{}{}:
	default:
	}
}
