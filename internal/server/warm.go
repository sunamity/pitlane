package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/store"
)

// Prepared disks (api.WarmSpec). An admin builds one by hand (cloud.bake with a project): a bake
// VM with a record of its own, counted in the caps, boots from the release image, joins as the
// machine of that record and runs the project's warm scope as its only job, pinned to it, at the
// newest commit that passed a job here and is on the trusted ref (the rule for snapshot writers).
// Its disk becomes a version of the project's prepared disk only if the server's own record shows
// that job passed on that machine at that commit; then the other versions are deleted.

const (
	// warmMargin is a build's time beyond its scope's timeout: boot, join, cleanup and capture.
	warmMargin = 20 * time.Minute
	// warmCommits is how many distinct passed commits are asked about the trusted ref, newest first.
	warmCommits = 20
	warmScan    = 500 // passed jobs read to find them
	// warmPoll is how often a build looks at its machine and job besides their own signals
	// (cloudState.poke): a lease that expires, say, sends none.
	warmPoll = 10 * time.Second
	// warmListTTL is how long a listing of a prepared disk's versions is shown before the loop
	// lists it again.
	warmListTTL = 10 * time.Minute
)

// warmBake is what a prepared disk's build adds to its bake.
type warmBake struct {
	project, scope, commit string
	job                    string        // its pinned job once submitted; under cloudState.mu
	why                    string        // why its watch ended it; under cloudState.mu
	poke                   chan struct{} // its machine joined or reported (cloudState.poke)
	watch                  sync.WaitGroup
}

// warmList is a prepared disk's versions as last listed at its provider.
type warmList struct {
	project string
	conn    cloud.Provider
	at      time.Time
	images  []cloud.WarmImage
	err     string
}

// startWarm builds project's prepared disk on provider p in the background (cloud.bake).
func (s *Server) startWarm(ctx context.Context, org string, p api.CloudProvider, conn cloud.Provider, project string) error {
	proj, err := s.store.Project(ctx, org, project)
	if err != nil {
		return err
	}
	if proj.Spec.Warm == nil {
		return fmt.Errorf("project %s has no warm block (warm: {scope: ...}) in its spec", project)
	}
	wb, ok := conn.(cloud.WarmBaker)
	if !ok {
		return fmt.Errorf("provider %s cannot build prepared disks", p.Name)
	}
	release := s.opts.Version
	if err := s.canBake(release); err != nil {
		return err
	}
	if !s.opts.PublicTLS {
		return errors.New("a prepared disk's VM joins over the public TLS listener: set tls in serve.yaml")
	}
	s.cloud.mu.Lock()
	r := s.cloud.runningOn(p.Name)
	s.cloud.mu.Unlock()
	if r != nil {
		return fmt.Errorf("provider %s builds %s now: one build at a time", p.Name, r.what())
	}
	from := s.cloud.imageFor(p.Name, conn) // the server's release: a restart forgets it
	if from == "" {
		if from, err = wb.Image(ctx, release); err != nil {
			return fmt.Errorf("provider %s: the release image: %s", p.Name, cloud.Scrub(err.Error()))
		}
	}
	if from == "" {
		return fmt.Errorf("provider %s has no image of %s: build the release image first (pitlane cloud bake %s)", p.Name, release, p.Name)
	}
	scope := proj.Spec.Warm.Scope
	commit, err := s.warmCommit(ctx, org, proj)
	if err != nil {
		return err
	}
	// The job as it will be submitted: it must fit the bake VM and its labels, or it never starts.
	images, _, err := s.submitInputs(ctx, org, proj, scope, commit)
	if err != nil {
		return err
	}
	spec, _, err := store.Resolve(proj, api.SubmitRequest{Project: project, Scope: scope, Commit: commit}, images)
	if err != nil {
		return err
	}
	pol, err := s.cloudPolicy(ctx, org)
	if err != nil {
		return err
	}
	pp, err := cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
	if err != nil {
		return err
	}
	size := sizeOf(p.Kind, wb.BakeSize())
	mem, _ := api.ParseSize(spec.Cost.Memory)
	if spec.Cost.CPUs > size.CPUs+1e-9 || mem > size.Mem {
		return fmt.Errorf("scope %s takes %g CPUs and %s, more than the bake VM (%s: %g CPUs, %s): lower its cost",
			scope, spec.Cost.CPUs, api.FormatSize(mem), size.Name, size.CPUs, api.FormatSize(size.Mem))
	}
	for _, l := range spec.Requires {
		if !slices.Contains(pp.Labels, l) {
			return fmt.Errorf("scope %s requires label %q, which the VMs of provider %s lack (they have %v)", scope, l, p.Name, pp.Labels)
		}
	}
	b := &bake{provider: p.Name, release: release, conn: conn,
		limit:    store.JobTimeout(proj.Spec, proj.Spec.Scopes[scope]) + warmMargin,
		warmBake: warmBake{project: project, scope: scope, commit: commit, poke: make(chan struct{}, 1)}}
	w := api.CloudWorker{Warm: project, Reason: fmt.Sprintf("prepared disk of %s at %s", project, shortCommit(commit))}
	bctx, err := s.beginBake(ctx, org, p, b, &w, size)
	if err != nil {
		return err
	}
	b.watch.Add(1)
	go s.watchWarm(bctx, org, b)
	key, version := cloud.WarmKey(org, project), cloud.WarmVersion(release, commit, s.now())
	server, pin, boot := strings.TrimRight(s.opts.PublicURL, "/"), s.opts.ServerPin, pp.BootTimeout
	go s.runBake(bctx, org, b, w, func(ctx context.Context, started func(string)) (string, error) {
		code := newSecret(api.JoinCodePrefix)
		if err := s.store.CreateWorkerInvite(ctx, org, hashSecret(code), s.now().Add(boot+inviteSlack), w.Name); err != nil {
			return "", fmt.Errorf("its join code: %v: %w", err, cloud.ErrRefused) // no provider call yet
		}
		script := cloud.WarmScript(cloud.Join{Server: server, Pin: pin, Code: code, Name: w.Name, CPUs: size.CPUs, Mem: size.Mem, Labels: pp.Labels})
		return wb.BakeWarm(ctx, cloud.WarmBake{Name: w.Name, From: from, Script: script, Key: key, Version: version, Started: started,
			Capture: func(ctx context.Context) error { return s.warmPassed(ctx, org, b) }})
	})
	return nil
}

// cloudPolicy is the org's cloud policy, defaults where the config does not parse.
func (s *Server) cloudPolicy(ctx context.Context, org string) (cloud.Policy, error) {
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return cloud.Policy{}, err
	}
	pol, _ := cloud.ParsePolicy(cfg)
	return pol, nil
}

func shortCommit(c string) string { return c[:min(12, len(c))] }

// warmCommit is the commit a prepared disk is built at: the newest one with a passed job of the
// project here (run, not a cached result) that the project's vcs says is on the trusted ref, the
// rule for snapshot writers (onTrustedRef). The server cannot read a branch head itself: commits
// reach it only with jobs.
func (s *Server) warmCommit(ctx context.Context, org string, p api.Project) (string, error) {
	ref := store.TrustedRef(p.Spec)
	if p.Spec.VCS == nil {
		return "", fmt.Errorf("project %s has no vcs: a prepared disk needs one to check its commit is on %s", p.Name, ref)
	}
	jobs, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StatePassed}, Project: p.Name, Limit: warmScan})
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	for _, j := range jobs { // newest first
		if j.CachedFrom != "" || seen[j.Commit] {
			continue
		}
		if seen[j.Commit] = true; len(seen) > warmCommits {
			break
		}
		if has, err := s.relay.Has(ctx, org, p.Name, j.Commit); err != nil || !has {
			continue
		}
		on, err := s.onTrustedRef(ctx, p, ref, j.Commit)
		if err != nil {
			return "", fmt.Errorf("checking commit %s against %s: %v", shortCommit(j.Commit), ref, err)
		}
		if on {
			return j.Commit, nil
		}
	}
	return "", fmt.Errorf("no commit on %s with a passed job of %s here (of the newest %d): run a job on a commit of %s first", ref, p.Name, warmCommits, ref)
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
	fail := func(why string) {
		s.cloud.mu.Lock()
		b.why = why
		s.cloud.mu.Unlock()
		b.cancel()
	}
	for {
		s.cloud.mu.Lock()
		id := b.job
		s.cloud.mu.Unlock()
		if id == "" {
			ms, err := s.machinesByWorker(ctx, org)
			if _, joined := ms[b.worker]; err == nil && joined {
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

// submitWarm submits build b's one job.
func (s *Server) submitWarm(ctx context.Context, org string, b *bake) error {
	p, err := s.store.Project(ctx, org, b.project)
	if err != nil {
		return err
	}
	if err := s.relay.Touch(ctx, org, b.project, b.commit); err != nil {
		return err
	}
	images, tree, err := s.submitInputs(ctx, org, p, b.scope, b.commit)
	if err != nil {
		return err
	}
	req := api.SubmitRequest{Project: b.project, Scope: b.scope, Commit: b.commit, NoCache: true}
	res, err := s.store.Submit(ctx, org, store.Submission{Request: req, Actor: cloudActor, Images: images, Tree: tree, Pin: b.worker,
		Snapshot: store.SnapshotGrant{Why: "read only: a prepared disk's build never writes"}})
	if err != nil {
		return err
	}
	id := res.Job.ID
	s.cloud.mu.Lock()
	b.job = id
	s.cloud.mu.Unlock()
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
// ran (no cached result), on the build's machine, at its commit, on its last attempt.
func (s *Server) warmPassed(ctx context.Context, org string, b *bake) error {
	s.cloud.mu.Lock()
	id := b.job
	s.cloud.mu.Unlock()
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
	case j.Pin != b.worker || j.Machine != b.worker:
		return fmt.Errorf("its job %s ran on %q, not on %s", j.ID, j.Machine, b.worker)
	case j.Commit != b.commit || j.Project != b.project || j.Scope != b.scope:
		return fmt.Errorf("its job %s is %s/%s at %s, not %s/%s at %s", j.ID, j.Project, j.Scope, shortCommit(j.Commit), b.project, b.scope, shortCommit(b.commit))
	}
	return nil
}

// cancelPinned cancels the jobs still queued or running that are pinned to machine.
func (s *Server) cancelPinned(ctx context.Context, org, machine, why string) error {
	jobs, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StateQueued, api.StateRunning}, Limit: allJobs})
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.Pin != machine {
			continue
		}
		if _, err := s.store.Cancel(ctx, org, j.ID, "its prepared disk's build ended: "+cloud.Scrub(why), cloudActor, false); err != nil {
			return err
		}
	}
	return nil
}

// warmBuilt ends a prepared disk's build: once a version is ready, every other version of the
// project's disk is deleted, ready or not; a failed build deletes nothing. data is its event's.
func (s *Server) warmBuilt(ctx context.Context, org string, b *bake, img string, err error, data map[string]any) {
	data["project"], data["commit"] = b.project, b.commit
	s.cloud.mu.Lock()
	if b.job != "" {
		data["job"] = b.job
	}
	s.cloud.mu.Unlock()
	wb, ok := b.conn.(cloud.WarmBaker)
	if !ok {
		return
	}
	key := cloud.WarmKey(org, b.project)
	vs, lerr := wb.WarmImages(ctx, key)
	if err == nil && lerr == nil {
		i := slices.IndexFunc(vs, func(v cloud.WarmImage) bool { return v.Ref == img })
		if i < 0 {
			data["note"] = "the new version is not listed yet: no other version deleted"
		} else {
			data["version"], data["mib"] = vs[i].Version, vs[i].MiB
			var deleted []string
			for _, v := range vs {
				if v.Ref == img {
					continue
				}
				if derr := wb.DeleteWarm(ctx, key, v.Version); derr != nil {
					s.log.Warn("cloud: deleting a prepared disk's old version", "project", b.project, "version", v.Version, "err", cloud.Scrub(derr.Error()))
					continue
				}
				deleted = append(deleted, v.Version)
				s.act(fmt.Sprintf("deleted version %s of the prepared disk of %s on %s: %s replaces it", v.Version, b.project, b.provider, vs[i].Version))
			}
			if len(deleted) > 0 {
				data["deleted"] = deleted
			}
			vs, lerr = wb.WarmImages(ctx, key)
		}
	}
	s.cloud.noteWarm(b.provider, b.project, b.conn, vs, lerr, s.now())
}

// deleteWarm deletes every version of project's prepared disk on provider p (cloud.bake with
// delete), unless one is being built there.
func (s *Server) deleteWarm(ctx context.Context, org string, p api.CloudProvider, conn cloud.Provider, project string) error {
	wb, ok := conn.(cloud.WarmBaker)
	if !ok {
		return fmt.Errorf("provider %s keeps no prepared disks", p.Name)
	}
	s.cloud.mu.Lock()
	b := s.cloud.bakes[bakeKey(p.Name, project)]
	building := b != nil && b.running
	s.cloud.mu.Unlock()
	if building {
		return fmt.Errorf("the prepared disk of %s is being built on %s: remove its VM (pitlane cloud remove %s) first", project, p.Name, b.worker)
	}
	key := cloud.WarmKey(org, project)
	vs, err := wb.WarmImages(ctx, key)
	if err != nil {
		return fmt.Errorf("provider %s: %s", p.Name, cloud.Scrub(err.Error()))
	}
	var deleted []string
	for _, v := range vs {
		if err := wb.DeleteWarm(ctx, key, v.Version); err != nil {
			err = fmt.Errorf("provider %s: deleting version %s: %s", p.Name, v.Version, cloud.Scrub(err.Error()))
			vs, _ = wb.WarmImages(ctx, key)
			s.cloud.noteWarm(p.Name, project, conn, vs, nil, s.now())
			return err
		}
		deleted = append(deleted, v.Version)
		s.act(fmt.Sprintf("deleted version %s of the prepared disk of %s on %s", v.Version, project, p.Name))
	}
	s.cloud.noteWarm(p.Name, project, conn, nil, nil, s.now())
	return s.store.CloudEvent(ctx, api.Event{Org: org, Type: api.EvCloudBaked, Actor: cloudActor,
		Data: map[string]any{"provider": p.Name, "project": project, "deleted": deleted}})
}

// noteWarm keeps a listing of project's prepared disk on provider for cloud.status.
func (c *cloudState) noteWarm(provider, project string, conn cloud.Provider, vs []cloud.WarmImage, err error, now time.Time) {
	l := warmList{project: project, conn: conn, at: now, images: vs}
	if err != nil {
		l.err = cloud.Scrub(err.Error())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.warm[bakeKey(provider, project)] = l
}

// listWarm lists, at each provider that keeps prepared disks, the disks of the projects with a
// warm block whose listing is older than warmListTTL (the loop's pass).
func (s *Server) listWarm(ctx context.Context, org string, provs map[string]*liveProvider) {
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
			s.cloud.mu.Lock()
			l, ok := s.cloud.warm[bakeKey(lp.cfg.Name, project)]
			s.cloud.mu.Unlock()
			if ok && l.conn == lp.conn && s.now().Sub(l.at) < warmListTTL {
				continue
			}
			vs, err := wb.WarmImages(ctx, cloud.WarmKey(org, project))
			s.cloud.noteWarm(lp.cfg.Name, project, lp.conn, vs, err, s.now())
		}
	}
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
	for key, l := range c.warm {
		if key != bakeKey(provider, l.project) || c.conns[provider].p != l.conn {
			continue // another provider's, or listed with a connector replaced since
		}
		d := disk(l.project)
		d.ListedAt = new(l.at.UTC())
		if l.err != "" {
			d.BuildError = cmp.Or(d.BuildError, "listing: "+l.err)
		}
		for _, v := range l.images {
			commit := ""
			if parts := strings.Split(v.Version, "-"); cloud.WarmRelease(v.Version) != "" {
				commit = parts[len(parts)-2]
			}
			d.Versions = append(d.Versions, api.WarmDiskVersion{Version: v.Version, Ready: v.Ready, MiB: v.MiB, Commit: commit})
		}
	}
	for _, b := range c.bakes {
		if b.project == "" || b.provider != provider {
			continue
		}
		d := disk(b.project)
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
