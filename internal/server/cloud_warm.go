package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
)

// Prepared disks (cloud.WarmBaker, api.WarmSpec): a new worker boots from the newest ready
// version, built with the server's release, of the prepared disk of the project most of its
// jobs belong to; else from the release image, as without one. A version is dropped as broken
// when a worker booted from it does not join by its boot_timeout (or fails at the provider
// before), or when the provider refuses to boot from it but takes the release image: no worker
// boots from it again, and the loop deletes it at the provider, each pass until that succeeds.
// No version is deleted while a worker that booted from it is not gone, as its disk may still
// read from it: a broken, replaced or deleted version in use is marked the same way and deleted
// by the loop once its workers are gone. What is marked is held in memory: after a restart a
// broken version that was not deleted yet costs one more boot_timeout, and a replaced or
// deleted one stays until the next build or delete.

const (
	warmListWait  = 3 * time.Second  // the longest a create waits for a listing of a prepared disk
	warmListRetry = time.Minute      // a create lists again after a failed listing this old
	warmDropWait  = 15 * time.Second // the longest a pass waits for each call that drops a version
)

// warmDrop is a version of a prepared disk to delete as broken, by its ref; version is ""
// when no listing told it yet.
type warmDrop struct {
	provider, project, ref, version string
	worker, reason                  string        // the worker that found it broken, and how
	cause                           string        // dropBootTimeout, dropRefused, dropFailedVM, dropReplaced or dropDeleted
	age, bootTimeout                time.Duration // the worker's, when it was found
}

// Why a prepared disk's version is dropped (the cause of cloud.warm_dropped).
const (
	dropBootTimeout = "boot_timeout" // a worker from it did not join in time: it may only have been slow
	dropRefused     = "refused"      // the provider refused to boot from it, and took the release image
	dropFailedVM    = "failed_vm"    // a worker's VM from it failed at the provider before it joined
	dropReplaced    = "replaced"     // a new version was built; it was kept while workers ran from it
	dropDeleted     = "deleted"      // pitlane cloud warm delete; it was kept while workers ran from it
)

// warmDeleted ends d's mark once it is deleted at its provider, bars it for good, and takes it
// out of the held listing in the same step: no start chooses it after (cloud.status shows it
// gone).
func (c *cloudState) warmDeleted(d warmDrop) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.warmDrops, d.id())
	c.warmGone[d.id()] = true
	if l, ok := c.warm[bakeID{d.provider, d.project}]; ok {
		l.images = slices.DeleteFunc(slices.Clone(l.images), func(v cloud.WarmImage) bool { return v.Ref == d.ref })
		c.warm[bakeID{d.provider, d.project}] = l
	}
}

// warmBarredLocked says whether no worker may boot from the version ref at provider: it is marked to
// be deleted, or was deleted. Callers hold c.mu, or use warmBarred.
func (c *cloudState) warmBarredLocked(provider, ref string) bool {
	_, marked := c.warmDrops[warmDropID{provider, ref}]
	return marked || c.warmGone[warmDropID{provider, ref}]
}

func (c *cloudState) warmBarred(provider, ref string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.warmBarredLocked(provider, ref)
}

// broken says whether d was dropped for a failure, not replaced or deleted.
func (d warmDrop) broken() bool { return d.cause != dropReplaced && d.cause != dropDeleted }

// warmUsers are, by provider and version ref, the workers not gone that booted from a prepared
// disk: a version is not deleted under them.
func (s *Server) warmUsers(ctx context.Context, org string) (map[warmDropID][]string, error) {
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return nil, err
	}
	users := map[warmDropID][]string{}
	for _, w := range ws {
		if w.State != api.WorkerGone && w.Warm != "" && !w.Bake {
			id := warmDropID{w.Provider, w.Image}
			users[id] = append(users[id], w.Name)
		}
	}
	return users, nil
}

// warmDropID keys cloudState.warmDrops: a provider and a version's ref there.
type warmDropID struct{ provider, ref string }

func (d warmDrop) id() warmDropID { return warmDropID{d.provider, d.ref} }

// warmFor is the prepared disk a worker on lp started for jobs boots from: the project most of
// them belong to (the first by name on a tie) and its newest ready version built with release,
// when lp has warm_boot on, its connector keeps prepared disks and that project has a warm block. A zero image is
// the release image; note says why when the versions could not be listed.
func (s *Server) warmFor(ctx context.Context, org string, lp *liveProvider, jobs []string, queue []cloud.Need, release string) (project string, img cloud.WarmImage, note string) {
	wb, ok := lp.conn.(cloud.WarmBaker)
	if !ok || !lp.cfg.WarmBoot {
		return "", img, ""
	}
	project = mostProject(jobs, queue)
	if project == "" {
		return "", img, ""
	}
	p, err := s.store.Project(ctx, org, project)
	if err != nil {
		if api.IsCode(err, api.CodeUnknownProject) {
			return "", img, ""
		}
		return "", img, fmt.Sprintf("project %s could not be read, the worker boots from the release image: %v", project, err)
	}
	if p.Spec.Warm == nil {
		return "", img, ""
	}
	imgs, err := s.warmImages(ctx, org, lp, wb, project)
	if err != nil {
		return "", img, fmt.Sprintf("provider %s: the prepared disks of %s could not be listed, the worker boots from the release image: %s",
			lp.cfg.Name, project, cloud.Scrub(err.Error()))
	}
	s.cloud.mu.Lock()
	defer s.cloud.mu.Unlock()
	img, ok = newestWarm(imgs, release, func(ref string) bool { return s.cloud.warmBarredLocked(lp.cfg.Name, ref) })
	if !ok {
		return "", cloud.WarmImage{}, ""
	}
	return project, img, ""
}

// warmImages lists the versions of project's prepared disk at lp: the loop's listing (listWarm,
// noteWarm) when it is younger than warmListTTL and was made with the same connector, a failed
// one only for warmListRetry; else it lists again, noted for the next. A provider that does not
// answer delays a create by warmListWait at most, once a while.
func (s *Server) warmImages(ctx context.Context, org string, lp *liveProvider, wb cloud.WarmBaker, project string) ([]cloud.WarmImage, error) {
	cs, now := s.cloud, s.now()
	cs.mu.Lock()
	l, ok := cs.warm[bakeID{lp.cfg.Name, project}]
	wait := cs.warmWait
	cs.mu.Unlock()
	if age := now.Sub(l.at); ok && l.conn == lp.conn && age < warmListTTL && (l.err == "" || age < warmListRetry) {
		if l.err != "" {
			return nil, errors.New(l.err)
		}
		return l.images, nil
	}
	lctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	vs, err := wb.WarmImages(lctx, cloud.WarmKey(org, project))
	cs.noteWarm(lp.cfg.Name, project, lp.conn, vs, err, now)
	return vs, err
}

// newestWarm is the newest ready version of imgs built with release that skip does not refuse:
// by the build time in its label, the later listed of two alike.
func newestWarm(imgs []cloud.WarmImage, release string, skip func(ref string) bool) (cloud.WarmImage, bool) {
	var best cloud.WarmImage
	found := false
	for _, v := range imgs {
		if !v.Ready || v.Ref == "" || !cloud.WarmBuiltWith(v.Version, release) || skip(v.Ref) {
			continue
		}
		if !found || cloud.WarmBuilt(v.Version) >= cloud.WarmBuilt(best.Version) {
			best, found = v, true
		}
	}
	return best, found
}

// mostProject is the project most of jobs belong to, by the queue; the first by name on a tie.
func mostProject(jobs []string, queue []cloud.Need) string {
	mine := map[string]bool{}
	for _, id := range jobs {
		mine[id] = true
	}
	n := map[string]int{}
	for _, q := range queue {
		if q.Project != "" && mine[q.ID] {
			n[q.Project]++
		}
	}
	best := ""
	for _, p := range slices.Sorted(maps.Keys(n)) {
		if n[p] > n[best] {
			best = p
		}
	}
	return best
}

// warmBrokenBy marks the prepared disk worker w booted from broken, with d's cause, reason and
// times: no worker boots from it again, and the loop deletes it (dropWarms). Its version comes
// from the listing it was chosen from, when that is still held. It returns the drop (an earlier
// one of the same version stands), and false when w booted from no prepared disk (a build's VM
// boots from the release image).
func (c *cloudState) warmBrokenBy(org string, w api.CloudWorker, d warmDrop) (warmDrop, bool) {
	if w.Warm == "" || w.Bake {
		return d, false
	}
	d.provider, d.project, d.ref, d.worker = w.Provider, w.Warm, w.Image, w.Name
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.warmDrops[d.id()]; ok {
		return old, true
	}
	if l, ok := c.warm[bakeID{w.Provider, w.Warm}]; ok && l.conn == c.conns[w.Provider].p {
		if i := slices.IndexFunc(l.images, func(v cloud.WarmImage) bool { return v.Ref == d.ref }); i >= 0 {
			d.version = l.images[i].Version
		}
	}
	c.warmDrops[d.id()] = d
	return d, true
}

// dropWarms deletes the versions marked at their providers, those no worker runs from; one that
// is not deleted stays marked, with a note, and is tried again next pass.
func (s *Server) dropWarms(ctx context.Context, org string, provs map[string]*liveProvider) []string {
	s.cloud.mu.Lock()
	drops := slices.SortedFunc(maps.Values(s.cloud.warmDrops), func(a, b warmDrop) int {
		return cmp.Or(cmp.Compare(a.provider, b.provider), cmp.Compare(a.ref, b.ref))
	})
	s.cloud.mu.Unlock()
	if len(drops) == 0 {
		return nil
	}
	users, err := s.warmUsers(ctx, org)
	if err != nil {
		return []string{fmt.Sprintf("no prepared disk deleted this pass: reading the workers: %v", err)}
	}
	var notes []string
	for _, d := range drops {
		if names := users[d.id()]; len(names) > 0 {
			notes = append(notes, fmt.Sprintf("provider %s: the prepared disk %s of %s is deleted once no worker runs from it (now %s): %s",
				d.provider, cmp.Or(d.version, d.ref), d.project, strings.Join(names, ", "), d.reason))
			continue
		}
		if lp := provs[d.provider]; lp != nil { // else not reachable now: its own note says so
			if note := s.dropWarm(ctx, org, lp, d); note != "" {
				notes = append(notes, note)
			}
		}
	}
	return notes
}

// dropWarm deletes the marked version d at lp (without its version, looked up by its ref: one
// not listed is gone), and notes and records it; else it says why not.
func (s *Server) dropWarm(ctx context.Context, org string, lp *liveProvider, d warmDrop) string {
	cs := s.cloud
	wb, ok := lp.conn.(cloud.WarmBaker)
	if !ok { // the provider was changed to a kind without prepared disks: nothing of it to delete
		cs.mu.Lock()
		delete(cs.warmDrops, d.id())
		cs.mu.Unlock()
		return ""
	}
	key, version := cloud.WarmKey(org, d.project), d.version
	var err error
	if version == "" {
		lctx, cancel := context.WithTimeout(ctx, warmDropWait)
		var imgs []cloud.WarmImage
		imgs, err = wb.WarmImages(lctx, key)
		cancel()
		if i := slices.IndexFunc(imgs, func(v cloud.WarmImage) bool { return v.Ref == d.ref }); err == nil && i >= 0 {
			version = imgs[i].Version
		}
	}
	if err == nil && version != "" {
		dctx, cancel := context.WithTimeout(ctx, warmDropWait)
		err = wb.DeleteWarm(dctx, key, version)
		cancel()
	}
	if err != nil {
		what := "the prepared disk"
		if d.broken() {
			what = "the broken prepared disk"
		}
		return fmt.Sprintf("provider %s: deleting %s %s of %s failed (tried again each pass; no worker boots from it): %s",
			lp.cfg.Name, what, d.ref, d.project, cloud.Scrub(err.Error()))
	}
	cs.warmDeleted(d)
	if version == "" {
		return "" // gone already
	}
	s.act(fmt.Sprintf("deleted prepared disk %s of %s on %s: %s", version, d.project, lp.cfg.Name, d.reason))
	data := map[string]any{"provider": lp.cfg.Name, "project": d.project, "version": version, "reason": d.reason, "cause": d.cause}
	if d.broken() { // a worker found it broken
		data["worker"], data["s"], data["boot_timeout"] = d.worker, d.age.Seconds(), api.FormatWait(d.bootTimeout)
	}
	if err := s.store.CloudEvent(context.WithoutCancel(ctx), api.Event{Org: org, Type: api.EvCloudWarmDropped, Actor: cloudActor, Project: d.project, Data: data}); err != nil {
		s.log.Error("cloud: recording a dropped prepared disk", "err", err)
	}
	return fmt.Sprintf("provider %s: dropped the prepared disk %s of %s (%s); workers boot from another ready version or the release image",
		lp.cfg.Name, version, d.project, d.reason)
}
