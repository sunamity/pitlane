package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/store"
)

// Prepared disks (api.WarmSpec). An admin builds one by hand (cloud.warm_build): a bake VM with
// a record of its own, counted in the caps, boots from the release image, joins as the machine
// of that record and runs the project's warm scope as its only job, pinned to it, at the newest
// commit that passed a job here and is on the trusted ref (the rule for snapshot writers). Its
// disk becomes a version of the project's prepared disk only if the server's own record shows
// that job passed on that machine at that commit; then the other versions are deleted.

const (
	// warmMargin is a build's time beyond its scope's timeout: boot, join, cleanup and capture.
	warmMargin = 20 * time.Minute
	// warmCommits is how many distinct passed commits not among the trusted ref's newest are
	// asked about it one by one, newest first.
	warmCommits = 20
	warmScan    = 500 // passed jobs read to find them
	// warmPoll is how often a build looks at its machine and job besides their own signals
	// (cloudState.poke): a lease that expires, say, sends none.
	warmPoll = 10 * time.Second
	// warmListTTL is how long a listing of the prepared disks is shown, and used for boots
	// (warmImages), before the loop lists them again.
	warmListTTL = 10 * time.Minute
)

// warmBake is what a prepared disk's build adds to its bake.
type warmBake struct {
	project, scope, commit string
	images                 store.ImageInputs // its job's, as checked before the build began
	tree                   string
	job                    atomic.Pointer[string] // its pinned job once submitted (jobID)
	poke                   chan struct{}          // its machine joined or reported (cloudState.poke)
	watch                  sync.WaitGroup
}

// jobID is the build's pinned job, "" before it is submitted.
func (w *warmBake) jobID() string {
	if id := w.job.Load(); id != nil {
		return *id
	}
	return ""
}

// warmList is a prepared disk's versions as last listed at its provider.
type warmList struct {
	conn   cloud.Provider
	at     time.Time
	images []cloud.WarmImage
	err    string
}

// startWarm builds project's prepared disk on provider p in the background (cloud.warm_build).
// The cheap refusals come first; the provider and the vcs are asked only then.
func (s *Server) startWarm(ctx context.Context, org string, cfg api.CloudConfig, p api.CloudProvider, conn cloud.Provider, project string) error {
	proj, err := s.store.Project(ctx, org, project)
	if err != nil {
		return err
	}
	if proj.Spec.Warm == nil {
		return api.E(api.CodeBadRequest, "", "project %s has no warm block (warm: {scope: ...}) in its spec", project)
	}
	wb, ok := conn.(cloud.WarmBaker)
	if !ok {
		return api.E(api.CodeBadRequest, "", "provider %s cannot build prepared disks", p.Name)
	}
	release := s.opts.Version
	if err := s.canBake(release); err != nil {
		return api.E(api.CodeBadRequest, "", "%v", err)
	}
	if !s.opts.PublicTLS {
		return api.E(api.CodeBadRequest, "", "a prepared disk's VM joins over the public TLS listener: set tls in serve.yaml")
	}
	// Early refusals only: beginBake checks both again under admit.
	s.cloud.mu.Lock()
	r := s.cloud.runningOn(p.Name)
	s.cloud.mu.Unlock()
	if r != nil {
		return oneBuild(p.Name, r)
	}
	if err := s.bakeRoom(ctx, org); err != nil {
		return err
	}
	from := s.cloud.imageFor(p.Name, conn) // the server's release: a restart forgets it
	if from == "" {
		if from, err = wb.Image(ctx, release); err != nil {
			return api.E(api.CodeBadRequest, "", "provider %s: the release image: %s", p.Name, cloud.Scrub(err.Error()))
		}
		if from != "" {
			s.cloud.mu.Lock()
			if s.cloud.conns[p.Name].p == conn {
				s.cloud.images[p.Name] = readyImage{release, from, conn}
			}
			s.cloud.mu.Unlock()
		}
	}
	if from == "" {
		return api.E(api.CodeBadRequest, "", "provider %s has no image of %s: build the release image first (pitlane cloud bake %s)", p.Name, release, p.Name)
	}
	scope, keepMirror := proj.Spec.Warm.Scope, proj.Spec.Warm.KeepMirror
	commit, err := s.warmCommit(ctx, org, proj)
	if err != nil {
		return err
	}
	// The job as it will be submitted: it must fit the bake VM and its labels, or it never starts.
	images, tree, err := s.submitInputs(ctx, org, proj, scope, commit)
	if err != nil {
		return err
	}
	spec, _, err := store.Resolve(proj, api.SubmitRequest{Project: project, Scope: scope, Commit: commit}, images)
	if err != nil {
		return api.E(api.CodeBadRequest, "", "%v", err)
	}
	pol, _ := cloud.ParsePolicy(cfg) // defaults where it does not parse
	pp, err := cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
	if err != nil {
		return api.E(api.CodeBadRequest, "", "%v", err)
	}
	size := sizeOf(p.Kind, wb.BakeSize())
	// Its services count too, as the scheduler fits a job by its total; CPUs without the
	// scheduler's overcommit, so a scope that passes is sure to lease on the VM.
	cpus, mem := spec.Total()
	if !cloud.Fits(size, pp.Labels, cloud.Need{CPUs: cpus, Mem: mem, Requires: spec.Requires}) {
		return api.E(api.CodeBadRequest, "", "scope %s takes %g CPUs and %s with its services and requires labels %v: the bake VM (%s: %g CPUs, %s) of provider %s, with labels %v, cannot run it",
			scope, cpus, api.FormatSize(mem), spec.Requires, size.Name, size.CPUs, api.FormatSize(size.Mem), p.Name, pp.Labels)
	}
	b := &bake{provider: p.Name, release: release, conn: conn, made: "prepared disk",
		limit:    store.JobTimeout(proj.Spec, proj.Spec.Scopes[scope]) + warmMargin,
		warmBake: warmBake{project: project, scope: scope, commit: commit, images: images, tree: tree, poke: make(chan struct{}, 1)}}
	b.finish = func(ctx context.Context, img string, err error, data map[string]any) {
		s.warmBuilt(ctx, org, b, img, err, data)
	}
	w := api.CloudWorker{Warm: project, Reason: fmt.Sprintf("prepared disk of %s at %s", project, shortCommit(commit))}
	bctx, err := s.beginBake(ctx, org, p, b, &w, size)
	if err != nil {
		return err
	}
	b.watch.Add(1)
	go s.watchWarm(bctx, org, b)
	key, version := cloud.WarmKey(org, project), cloud.WarmVersion(release, commit, s.now())
	labels, boot := pp.Labels, pp.BootTimeout
	go s.runBake(bctx, org, b, w, func(ctx context.Context, started func(string)) (string, error) {
		j, err := s.workerJoin(ctx, org, w.Name, size, labels, boot)
		if err != nil {
			return "", fmt.Errorf("its join code: %v: %w", err, cloud.ErrRefused) // no provider call yet
		}
		return wb.BakeWarm(ctx, cloud.WarmBake{Name: w.Name, From: from, Script: cloud.WarmScript(j, keepMirror), Key: key, Version: version, Started: started,
			Capture: func(ctx context.Context) error { return s.warmPassed(ctx, org, b) }})
	})
	return nil
}

func shortCommit(c string) string { return c[:min(12, len(c))] }

// warmCommit is the commit a prepared disk is built at: the newest one with a passed job of the
// project here (run, not a cached result) that the project's vcs says is on the trusted ref, the
// rule for snapshot writers (onTrustedRef). The server cannot read a branch head itself: commits
// reach it only with jobs.
//
// Most passed jobs may be checks of other branches, so the ref's newest commits are read first,
// in one request, and the newest passed job among them wins however many others are newer. Only
// if none is there are the newest warmCommits distinct commits asked one by one, for one older
// than that page. A commit the forge does not know is not on the ref (vcs.Contains); a failure
// to ask the forge ends the search.
func (s *Server) warmCommit(ctx context.Context, org string, p api.Project) (string, error) {
	ref := store.TrustedRef(p.Spec)
	if p.Spec.VCS == nil {
		return "", api.E(api.CodeBadRequest, "", "project %s has no vcs: a prepared disk needs one to check its commit is on %s", p.Name, ref)
	}
	jobs, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StatePassed}, Project: p.Name, Limit: warmScan})
	if err != nil {
		return "", err
	}
	var commits []string // distinct, newest first
	seen := map[string]bool{}
	for _, j := range jobs {
		if j.CachedFrom == "" && !seen[j.Commit] {
			seen[j.Commit] = true
			commits = append(commits, j.Commit)
		}
	}
	mirrored := func(c string) bool {
		has, err := s.relay.Has(ctx, org, p.Name, c)
		return err == nil && has
	}
	if s.branchCommits != nil {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		onRef, err := s.branchCommits(cctx, p, ref)
		cancel()
		if err != nil {
			return "", api.E(api.CodeBadRequest, "", "reading the newest commits of %s: %v", ref, err)
		}
		on := make(map[string]bool, len(onRef))
		for _, c := range onRef {
			on[c] = true
		}
		for _, c := range commits {
			if on[c] && mirrored(c) {
				return c, nil
			}
		}
		// Not in the page: only an older commit of the ref can still be one.
		commits = slices.DeleteFunc(commits, func(c string) bool { return on[c] })
	}
	for _, c := range commits[:min(len(commits), warmCommits)] {
		if !mirrored(c) {
			continue
		}
		on, err := s.onTrustedRef(ctx, p, ref, c)
		if err != nil {
			return "", api.E(api.CodeBadRequest, "", "checking commit %s against %s: %v", shortCommit(c), ref, err)
		}
		if on {
			return c, nil
		}
	}
	return "", api.E(api.CodeBadRequest, "", "no commit on %s with a passed job of %s here (the newest commits of %s, and the newest %d others): run a job on a commit of %s first", ref, p.Name, ref, warmCommits, ref)
}

// watchWarm submits build b's job once its machine has joined (the warm scope at b's commit,
// pinned to that machine, read-only to the snapshot cache, reusing no result), then follows that
// job's state on the server, never the VM's word: an end other than passed, or a return to the
// queue (yielded, preempted, out of memory: its agent's --once has exited and nothing will run
// it), ends the build at once. A passed job leaves the capture to the VM's power-off, within the
// build's limit. It ends with ctx, which the build's end cancels.
func (s *Server) watchWarm(ctx context.Context, org string, b *bake) {
	defer b.watch.Done()
	t := time.NewTicker(warmPoll)
	defer t.Stop()
	fail := func(why string) { b.cancel(errors.New(why)) }
	for {
		if id := b.jobID(); id == "" {
			ms, err := s.store.Machines(ctx, org)
			if err == nil && slices.ContainsFunc(ms, func(m api.Machine) bool { return m.CloudWorker == b.worker }) {
				if err := s.submitWarm(ctx, org, b); err != nil {
					if ctx.Err() == nil {
						fail("its job was not submitted: " + err.Error())
					}
					return
				}
				continue
			}
		} else if j, err := s.store.Job(ctx, org, id); err == nil {
			switch {
			case j.State == api.StatePassed:
				return
			case api.Final(j.State):
				why := fmt.Sprintf("its job %s ended %s", id, j.State)
				if j.Reason != "" {
					why += ": " + j.Reason
				}
				fail(why)
				return
			case j.State == api.StateQueued && j.Attempt > 0:
				fail(fmt.Sprintf("its job %s went back to the queue after attempt %d: the VM runs one attempt only", id, j.Attempt))
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-b.poke:
		case <-t.C:
		}
	}
}

// submitWarm submits build b's one job, from the inputs startWarm checked.
func (s *Server) submitWarm(ctx context.Context, org string, b *bake) error {
	if err := s.relay.Touch(ctx, org, b.project, b.commit); err != nil {
		return err
	}
	req := api.SubmitRequest{Project: b.project, Scope: b.scope, Commit: b.commit, NoCache: true}
	res, err := s.store.Submit(ctx, org, store.Submission{Request: req, Actor: cloudActor, Images: b.images, Tree: b.tree, Pin: b.worker,
		Snapshot: store.SnapshotGrant{Why: "read only: a prepared disk's build never writes"}})
	if err != nil {
		return err
	}
	id := res.Job.ID
	b.job.Store(&id)
	if _, err := s.store.CloudWorkerStep(ctx, org, b.worker, store.WorkerStep{Kind: store.StepNote, Note: func(w *api.CloudWorker) { w.Jobs = []string{id} }}); err != nil {
		s.log.Warn("cloud: noting a prepared disk's job", "worker", b.worker, "err", err)
	}
	s.log.Info("cloud: prepared disk's job submitted", "project", b.project, "commit", b.commit, "job", id, "machine", b.worker)
	return nil
}

// poke tells the prepared disk's build whose VM is worker that its machine joined or reported.
func (c *cloudState) poke(worker string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.bakes {
		if b.running && b.worker == worker && b.poke != nil {
			select {
			case b.poke <- struct{}{}:
			default:
			}
		}
	}
}

// warmPassed is a build's capture check, from the server's own record: its pinned job passed,
// ran (no cached result), on the build's machine, at its commit, on its first attempt.
func (s *Server) warmPassed(ctx context.Context, org string, b *bake) error {
	id := b.jobID()
	if id == "" {
		return errors.New("its job was never submitted (did the VM join?)")
	}
	j, err := s.store.Job(ctx, org, id)
	switch {
	case err != nil:
		return err
	case j.State != api.StatePassed:
		return fmt.Errorf("its job %s is %s, not passed", j.ID, j.State)
	case j.CachedFrom != "":
		return fmt.Errorf("its job %s reused the result of %s", j.ID, j.CachedFrom)
	case j.Attempt != 1:
		return fmt.Errorf("its job %s passed on attempt %d; the VM runs one attempt only", j.ID, j.Attempt)
	case j.Pin != b.worker || j.Machine != b.worker:
		return fmt.Errorf("its job %s ran on %q, not on %s", j.ID, j.Machine, b.worker)
	case j.Commit != b.commit || j.Project != b.project || j.Scope != b.scope:
		return fmt.Errorf("its job %s is %s/%s at %s, not %s/%s at %s", j.ID, j.Project, j.Scope, shortCommit(j.Commit), b.project, b.scope, shortCommit(b.commit))
	}
	return nil
}

// warmBuilt ends a prepared disk's build (its bake's finish): once a version is ready, every
// other version of the project's disk is deleted, ready or not; a failed build deletes nothing.
// data is its event's.
func (s *Server) warmBuilt(ctx context.Context, org string, b *bake, img string, err error, data map[string]any) {
	data["project"], data["commit"] = b.project, b.commit
	if id := b.jobID(); id != "" {
		data["job"] = id
	}
	wb := b.conn.(cloud.WarmBaker) // startWarm checked
	key := cloud.WarmKey(org, b.project)
	vs, lerr := wb.WarmImages(ctx, key)
	if err == nil && lerr == nil {
		i := slices.IndexFunc(vs, func(v cloud.WarmImage) bool { return v.Ref == img })
		if i < 0 {
			data["note"] = "the new version is not listed yet: no other version deleted"
		} else {
			data["version"], data["mib"] = vs[i].Version, vs[i].MiB
			deleted, kept, _ := s.deleteWarmVersions(ctx, wb, org, b.provider, b.project, vs, img)
			if len(deleted) > 0 {
				data["deleted"] = deleted
			}
			if len(kept) > 0 {
				data["kept"] = kept
			}
			vs, lerr = wb.WarmImages(ctx, key)
		}
	}
	s.cloud.noteWarm(b.provider, b.project, b.conn, vs, lerr, s.now())
}

// deleteWarmVersions deletes the versions vs of project's prepared disk on provider, all but the
// one whose ref is keep ("": none), and those a worker not gone booted from: it marks each first
// (no worker boots from it after), so the loop deletes those kept and those whose delete failed
// once no worker runs from them (dropWarms). It returns those deleted, those kept, and the first
// failure.
func (s *Server) deleteWarmVersions(ctx context.Context, wb cloud.WarmBaker, org, provider, project string, vs []cloud.WarmImage, keep string) (deleted, kept []string, failed error) {
	key := cloud.WarmKey(org, project)
	cause, why := dropDeleted, "deleted by pitlane cloud warm delete"
	if i := slices.IndexFunc(vs, func(v cloud.WarmImage) bool { return keep != "" && v.Ref == keep }); i >= 0 {
		cause, why = dropReplaced, vs[i].Version+" replaces it"
	}
	vs = slices.DeleteFunc(slices.Clone(vs), func(v cloud.WarmImage) bool { return keep != "" && v.Ref == keep })
	cs := s.cloud
	cs.mu.Lock()
	for _, v := range vs {
		d := warmDrop{provider: provider, project: project, ref: v.Ref, version: v.Version, cause: cause, reason: why}
		if _, ok := cs.warmDrops[d.id()]; !ok {
			cs.warmDrops[d.id()] = d
		}
	}
	cs.mu.Unlock()
	users, err := s.warmUsers(ctx, org)
	if err != nil {
		for _, v := range vs {
			kept = append(kept, v.Version)
		}
		return nil, kept, fmt.Errorf("reading the workers: %v; the loop deletes the versions once no worker runs from them", err)
	}
	for _, v := range vs {
		id := warmDropID{provider, v.Ref}
		if names := users[id]; len(names) > 0 {
			kept = append(kept, v.Version)
			s.act(fmt.Sprintf("kept version %s of the prepared disk of %s on %s while %s run from it (%s); deleted once they are gone",
				v.Version, project, provider, strings.Join(names, ", "), why))
			continue
		}
		if err := wb.DeleteWarm(ctx, key, v.Version); err != nil {
			err = fmt.Errorf("provider %s: deleting version %s of the prepared disk of %s: %s (tried again each pass)", provider, v.Version, project, cloud.Scrub(err.Error()))
			s.log.Warn("cloud: " + err.Error())
			failed = cmp.Or(failed, err)
			continue
		}
		cs.warmDeleted(warmDrop{provider: provider, project: project, ref: v.Ref})
		deleted = append(deleted, v.Version)
		s.act(fmt.Sprintf("deleted version %s of the prepared disk of %s on %s: %s", v.Version, project, provider, why))
	}
	return deleted, kept, failed
}

// deleteWarm deletes every version of project's prepared disk on provider p (cloud.warm_delete),
// unless one is being built there.
func (s *Server) deleteWarm(ctx context.Context, org string, _ api.CloudConfig, p api.CloudProvider, conn cloud.Provider, project string) error {
	wb, ok := conn.(cloud.WarmBaker)
	if !ok {
		return api.E(api.CodeBadRequest, "", "provider %s keeps no prepared disks", p.Name)
	}
	s.cloud.mu.Lock()
	b := s.cloud.bakes[bakeID{p.Name, project}]
	building := b != nil && b.running
	s.cloud.mu.Unlock()
	if building {
		return api.E(api.CodeBadRequest, "", "the prepared disk of %s is being built on %s: remove its VM (pitlane cloud remove %s) first", project, p.Name, b.worker)
	}
	key := cloud.WarmKey(org, project)
	vs, err := wb.WarmImages(ctx, key)
	if err != nil {
		return api.E(api.CodeBadRequest, "", "provider %s: %s", p.Name, cloud.Scrub(err.Error()))
	}
	deleted, kept, derr := s.deleteWarmVersions(ctx, wb, org, p.Name, project, vs, "")
	if derr != nil || len(kept) > 0 {
		vs, err = wb.WarmImages(ctx, key)
		s.cloud.noteWarm(p.Name, project, conn, vs, err, s.now())
	} else {
		s.cloud.noteWarm(p.Name, project, conn, nil, nil, s.now())
	}
	data := map[string]any{"provider": p.Name, "project": project, "deleted": deleted}
	if len(kept) > 0 {
		data["kept"] = kept
	}
	if derr != nil {
		data["error"] = derr.Error()
	}
	if err := s.store.CloudEvent(ctx, api.Event{Org: org, Type: api.EvCloudBaked, Actor: cloudActor, Data: data}); err != nil {
		return err
	}
	if derr != nil {
		return api.E(api.CodeBadRequest, "", "%v", derr)
	}
	return nil
}

// noteWarm keeps a listing of project's prepared disk on provider for cloud.status and boots.
func (c *cloudState) noteWarm(provider, project string, conn cloud.Provider, vs []cloud.WarmImage, err error, now time.Time) {
	l := warmList{conn: conn, at: now, images: vs}
	if err != nil {
		l.err = cloud.Scrub(err.Error())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A listing taken before a delete may still show the version: it is left out.
	l.images = slices.DeleteFunc(slices.Clone(l.images), func(v cloud.WarmImage) bool { return c.warmGone[warmDropID{provider, v.Ref}] })
	c.warm[bakeID{provider, project}] = l
}

// listWarm lists, at each provider that keeps prepared disks, the disks of the projects with a
// warm block, every warmListTTL (the loop's pass; a new connector lists at once).
func (s *Server) listWarm(ctx context.Context, org string, provs map[string]*liveProvider) {
	cs := s.cloud
	cs.mu.Lock()
	recent := s.now().Sub(cs.warmAt) < warmListTTL
	cs.mu.Unlock()
	if recent {
		return
	}
	var projects []string
	for _, lp := range provs {
		wb, ok := lp.conn.(cloud.WarmBaker)
		if !ok {
			continue
		}
		if projects == nil {
			ps, err := s.store.Projects(ctx, org)
			if err != nil {
				return
			}
			projects = []string{}
			for _, p := range ps {
				if p.Spec.Warm != nil {
					projects = append(projects, p.Name)
				}
			}
		}
		for _, project := range projects {
			vs, err := wb.WarmImages(ctx, cloud.WarmKey(org, project))
			cs.noteWarm(lp.cfg.Name, project, lp.conn, vs, err, s.now())
		}
	}
	cs.mu.Lock()
	cs.warmAt = s.now()
	cs.mu.Unlock()
}

// warmDisks is what cloud.status shows of provider's prepared disks: each project's versions as
// last listed, and its build running or failed here. mu held.
func (c *cloudState) warmDisks(provider string) []api.WarmDisk {
	byProject := map[string]*api.WarmDisk{}
	disk := func(project string) *api.WarmDisk {
		if byProject[project] == nil {
			byProject[project] = &api.WarmDisk{Project: project, Versions: []api.WarmDiskVersion{}}
		}
		return byProject[project]
	}
	for id, l := range c.warm {
		if id.provider != provider || c.conns[provider].p != l.conn {
			continue // another provider's, or listed with a connector replaced since
		}
		d := disk(id.project)
		d.ListedAt, d.ListError = new(l.at.UTC()), l.err
		for _, v := range l.images {
			d.Versions = append(d.Versions, api.WarmDiskVersion{Version: v.Version, Ready: v.Ready, MiB: v.MiB, Commit: cloud.WarmCommit(v.Version)})
		}
	}
	for id, b := range c.bakes {
		if id.project == "" || id.provider != provider {
			continue
		}
		d := disk(id.project)
		switch {
		case b.running:
			d.Build = fmt.Sprintf("building %s since %s", shortCommit(b.commit), b.since.UTC().Format(time.RFC3339))
		case b.err != "":
			d.Build = fmt.Sprintf("build of %s failed %s", shortCommit(b.commit), b.failed.UTC().Format(time.RFC3339))
			d.BuildError = b.err
		}
	}
	var out []api.WarmDisk
	for _, d := range byProject {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b api.WarmDisk) int { return strings.Compare(a.Project, b.Project) })
	return out
}
