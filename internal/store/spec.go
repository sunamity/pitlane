package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/screens"
	"gopkg.in/yaml.v3"
)

// Defaults applied when a job is resolved.
const (
	DefaultTimeout    = time.Hour
	DefaultOutputsMax = 1 << 20
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-_.]{0,62}$`)

// ValidName reports whether s is a valid project, scope, class, service, cache, token or machine name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

var commitRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidCommit reports whether s is a full lowercase object name (SHA-1 or SHA-256).
func ValidCommit(s string) bool { return commitRE.MatchString(s) }

// ValidateSpec checks a project spec and reports every problem at once (code invalid_spec).
func ValidateSpec(s api.ProjectSpec) error {
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if !ValidName(s.Project) {
		bad("project name %q must match %s", s.Project, nameRE)
	}
	projectImage := checkImage(bad, "project", s.Image, s.Build)
	if s.Timeout != "" {
		checkDuration(bad, "timeout", s.Timeout)
	}
	if s.OutputsMax != "" {
		if _, err := api.ParseSize(s.OutputsMax); err != nil {
			bad("outputs_max: %v", err)
		}
	}
	checkCaches(bad, "", s.Caches)
	if len(s.Scopes) == 0 {
		bad("at least one scope is required")
	}
	for _, name := range slices.Sorted(maps.Keys(s.Scopes)) {
		sc := s.Scopes[name]
		if !ValidName(name) {
			bad("scope name %q is invalid", name)
		}
		if sc.Command == "" && !sc.AllowCommand {
			bad("scope %s: needs command or allow_command", name)
		}
		if !checkImage(bad, "scope "+name, sc.Image, sc.Build) && !projectImage {
			bad("scope %s: needs an image or a build (here or on the project)", name)
		}
		if sc.Cost.CPUs <= 0 {
			bad("scope %s: cost.cpus must be > 0", name)
		}
		if m, err := api.ParseSize(sc.Cost.Memory); err != nil || m <= 0 {
			bad("scope %s: cost.memory %q must be a size like 4GiB", name, sc.Cost.Memory)
		}
		if sc.Cost.Class != "" && !ValidName(sc.Cost.Class) {
			bad("scope %s: cost.class %q is invalid", name, sc.Cost.Class)
		}
		if sc.Shards != 0 && (sc.Shards < 2 || sc.Shards > api.MaxShards) {
			bad("scope %s: shards %d must be between 2 and %d", name, sc.Shards, api.MaxShards)
		}
		if c := sc.ShardCost; c != nil {
			if c.CPUs <= 0 {
				bad("scope %s: shard_cost.cpus must be > 0", name)
			}
			if m, err := api.ParseSize(c.Memory); err != nil || m <= 0 {
				bad("scope %s: shard_cost.memory %q must be a size like 2GiB", name, c.Memory)
			}
			if c.Class != "" {
				bad("scope %s: shard_cost.class is not allowed (cost.class covers every shard)", name)
			}
		}
		if sc.Timeout != "" {
			checkDuration(bad, "scope "+name+": timeout", sc.Timeout)
		}
		jobTimeout := JobTimeout(s, sc)
		checkCaches(bad, "scope "+name+": ", sc.Caches)
		checkJobCaches(bad, "scope "+name+": ", jobCaches(s, sc), sc.Services)
		for _, svc := range slices.Sorted(maps.Keys(sc.Services)) {
			def := sc.Services[svc]
			if !ValidName(svc) {
				bad("scope %s: service name %q is invalid", name, svc)
			}
			if !checkImage(bad, "scope "+name+": service "+svc, def.Image, def.Build) {
				bad("scope %s: service %s needs an image or a build", name, svc)
			}
			if def.ImageBuild != nil {
				bad("scope %s: service %s: image_build is set by the server; use build", name, svc)
			}
			if c := def.Cost; c != nil {
				if c.CPUs <= 0 {
					bad("scope %s: service %s: cost.cpus must be > 0", name, svc)
				}
				if m, err := api.ParseSize(c.Memory); err != nil || m <= 0 {
					bad("scope %s: service %s: cost.memory %q must be a size like 512MiB", name, svc, c.Memory)
				}
				if c.Class != "" {
					bad("scope %s: service %s: cost.class is not allowed on a service (the job's class covers it)", name, svc)
				}
			}
			where := "scope " + name + ": service " + svc + ": "
			if def.Ready != nil {
				checkReady(bad, where, *def.Ready, jobTimeout)
			}
			checkCaches(bad, where, def.Caches)
			for _, cn := range slices.Sorted(maps.Keys(def.Caches)) {
				if def.Caches[cn].Sync != "" {
					bad("%scache %s: sync belongs on the project's or the scope's cache of that name, not a service's", where, cn)
				}
			}
		}
	}
	if s.VCS != nil {
		validateVCS(bad, *s.VCS)
	}
	validateSnapshots(bad, s)
	if w := s.Warm; w != nil {
		switch sc, ok := s.Scopes[w.Scope]; {
		case !ok:
			bad("warm.scope %q is not a scope of the project", w.Scope)
		case sc.Shards > 1:
			bad("warm.scope %s has shards: one job fills a prepared disk", w.Scope)
		}
	}
	if sc := s.Screens; sc != nil {
		for _, e := range screens.CheckSpec(*sc) {
			bad("screens: %s", e)
		}
	}
	if is := s.Issues; is != nil {
		if is.Key != "" && !api.ValidIssueKey(is.Key) {
			bad("issues.key %q must be 2-10 of A-Z and 0-9, starting with a letter", is.Key)
		}
		switch is.Expose {
		case "", api.ScopeRead, api.ScopeSubmit, api.ScopeOperate:
		default:
			bad("issues.expose %q must be read, submit or operate (default submit)", is.Expose)
		}
	}
	if len(errs) > 0 {
		return api.E(api.CodeInvalidSpec, "fix the spec and apply again", "%s", strings.Join(errs, "; "))
	}
	return nil
}

// validateSnapshots checks the project's snapshots block and the scopes' access to it.
func validateSnapshots(bad func(string, ...any), s api.ProjectSpec) {
	for _, name := range slices.Sorted(maps.Keys(s.Scopes)) {
		switch s.Scopes[name].Snapshots {
		case "":
		case api.SnapshotRead, api.SnapshotWrite:
			if s.Snapshots == nil {
				bad("scope %s: snapshots needs the project's snapshots block", name)
			}
		default:
			bad("scope %s: snapshots %q must be read or write", name, s.Scopes[name].Snapshots)
		}
	}
	sn := s.Snapshots
	if sn == nil {
		return
	}
	if sn.Name != "" && !api.ValidSnapshotName(sn.Name) {
		bad("snapshots.name %q must be letters, digits and underscores, starting with a letter (at most 32)", sn.Name)
	}
	if sn.TrustedRef != "" && !branchRE.MatchString(sn.TrustedRef) {
		bad("snapshots.trusted_ref %q is not a branch name", sn.TrustedRef)
	}
	if sn.EntryMax != "" {
		if n, err := api.ParseSize(sn.EntryMax); err != nil || n <= 0 || n > api.SnapshotEntryLimit {
			bad("snapshots.entry_max %q must be a size up to %s", sn.EntryMax, api.FormatSize(api.SnapshotEntryLimit))
		}
	}
	if sn.Keep < 0 || sn.Keep > api.MaxSnapshotKeep {
		bad("snapshots.keep %d must be between 1 and %d (0: the default, %d)", sn.Keep, api.MaxSnapshotKeep, api.DefaultSnapshotKeep)
	}
	if sn.TTL != "" {
		if d, err := time.ParseDuration(sn.TTL); err != nil || d < api.MinSnapshotTTL || d > api.MaxSnapshotTTL {
			bad("snapshots.ttl %q must be a duration from 1h to 720h", sn.TTL)
		}
	}
}

// SnapshotLimits are a project's snapshot cache bounds with their defaults: the largest entry,
// the entries kept per platform and how long one is kept. ok is false without a snapshots block.
func SnapshotLimits(s api.ProjectSpec) (entryMax int64, keep int, ttl time.Duration, ok bool) {
	sn := s.Snapshots
	if sn == nil {
		return 0, 0, 0, false
	}
	entryMax, keep, ttl = api.DefaultSnapshotEntryMax, api.DefaultSnapshotKeep, api.DefaultSnapshotTTL
	if n, err := api.ParseSize(sn.EntryMax); sn.EntryMax != "" && err == nil && n > 0 {
		entryMax = min(n, api.SnapshotEntryLimit)
	}
	if sn.Keep > 0 {
		keep = min(sn.Keep, api.MaxSnapshotKeep)
	}
	if d, err := time.ParseDuration(sn.TTL); sn.TTL != "" && err == nil {
		ttl = min(max(d, api.MinSnapshotTTL), api.MaxSnapshotTTL)
	}
	return entryMax, keep, ttl, true
}

// TrustedRef is the branch whose commits may write a project's snapshot cache: snapshots.trusted_ref,
// else vcs.default_branch, else main.
func TrustedRef(s api.ProjectSpec) string {
	if s.Snapshots != nil && s.Snapshots.TrustedRef != "" {
		return s.Snapshots.TrustedRef
	}
	if s.VCS != nil {
		return s.VCS.Branch()
	}
	return "main"
}

// SnapshotGrant is the server's decision on whether a submission may write the snapshot cache
// (Submission.Snapshot). Only the server sets it, never a field of the request.
type SnapshotGrant struct {
	Write bool
	Why   string
}

// SnapshotAccess is the job's frozen access to the snapshot cache: nil when its scope has none;
// write only with the grant and a scope that declares write.
func SnapshotAccess(p api.Project, scope string, g SnapshotGrant) *api.JobSnapshots {
	sc, ok := p.Spec.Scopes[scope]
	entryMax, _, _, has := SnapshotLimits(p.Spec)
	if !ok || !has || (sc.Snapshots != api.SnapshotRead && sc.Snapshots != api.SnapshotWrite) {
		return nil
	}
	js := &api.JobSnapshots{Name: p.Spec.Snapshots.Name, EntryMax: entryMax, Why: "read only: the scope reads snapshots"}
	if sc.Snapshots == api.SnapshotWrite {
		js.Write, js.Why = g.Write, g.Why
	}
	return js
}

// orgOf is the project's org (DefaultOrg for a project record without one).
func orgOf(p api.Project) string {
	if p.Org == "" {
		return api.DefaultOrg
	}
	return p.Org
}

// checkImage checks an image/build pair: at most one of them, the build's paths valid, the image
// not a name Pitlane reserves. It reports whether one was given.
func checkImage(bad func(string, ...any), what, image string, build *api.ImageBuildSpec) bool {
	hasImage := strings.TrimSpace(image) != ""
	if hasImage && build != nil {
		bad("%s: give image or build, not both", what)
	}
	if hasImage && api.ReservedImage(image) {
		bad("%s: image %q is a name Pitlane reserves (pitlane.local/… for built images, pitlane-base for the machines' base image); "+
			"build on the base with build: and ARG PITLANE_BASE / FROM ${PITLANE_BASE}", what, image)
	}
	if build != nil {
		checkBuild(bad, what, build)
	}
	return hasImage || build != nil
}

var (
	repoRE   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	branchRE = regexp.MustCompile(`^[^\s~^:?*\[\\]+$`)
)

// dots reports a path segment that is "." or "..".
func dots(s string) bool { return s == "." || s == ".." }

func validateVCS(bad func(string, ...any), v api.VCSSpec) {
	if v.Provider != api.VCSGitHub {
		bad("vcs.provider %q: only %q is supported", v.Provider, api.VCSGitHub)
	}
	if owner, name, _ := strings.Cut(v.Repo, "/"); !repoRE.MatchString(v.Repo) || dots(owner) || dots(name) {
		bad("vcs.repo %q must be owner/name", v.Repo)
	}
	switch v.Expose {
	case "", api.ScopeRead, api.ScopeOperate:
	default:
		bad("vcs.expose %q must be read or operate (default operate)", v.Expose)
	}
	if v.DefaultBranch != "" && !branchRE.MatchString(v.DefaultBranch) {
		bad("vcs.default_branch %q is not a branch name", v.DefaultBranch)
	}
	if l := v.ApprovalLabel; l != "" && (len(l) > 100 || strings.TrimSpace(l) != l || strings.ContainsFunc(l, unicode.IsControl)) {
		bad("vcs.approval_label %q must be a label name (at most 100 characters, no control characters or surrounding spaces)", l)
	}
	if r := v.Release; r != nil {
		switch r.Convention {
		case api.ReleasePlease, api.ReleaseConventional, api.ReleaseTags:
		default:
			bad("vcs.release.convention %q must be %s, %s or %s", r.Convention, api.ReleasePlease, api.ReleaseConventional, api.ReleaseTags)
		}
		if _, err := path.Match(r.TagPattern, ""); err != nil {
			bad("vcs.release.tag_pattern %q: %v", r.TagPattern, err)
		}
	}
}

// checkCaches checks cache names and paths. A path may be any clean absolute path (a home
// directory, a runtime's download cache, /opt/…) except the root, the kernel's filesystems and
// the agent's own mounts. checkJobCaches checks what each container mounts as a whole.
func checkCaches(bad func(string, ...any), where string, caches map[string]api.Cache) {
	for _, name := range slices.Sorted(maps.Keys(caches)) {
		p := caches[name].Path
		if !ValidName(name) {
			bad("%scache name %q is invalid", where, name)
		}
		switch {
		case !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/":
			bad("%scache %s: path %q must be a clean absolute path other than /, like /root/.cache/deps", where, name, p)
		case reservedPath(p) != "":
			bad("%scache %s: path %q is under %s, which a cache cannot replace", where, name, p, reservedPath(p))
		}
		if sy := caches[name].Sync; sy != "" {
			switch {
			case caches[name].PerJob:
				bad("%scache %s: a per_job cache cannot sync (it is empty for every job)", where, name)
			case !api.ValidCacheSync(sy):
				bad("%scache %s: sync %q must be a plain subdirectory name like shared (at most three levels, no dots at the start)", where, name, sy)
			}
		}
	}
}

// samePath reports two caches of one container at one path.
func samePath(bad func(string, ...any), where string, caches map[string]api.Cache) {
	at := map[string]string{} // path -> cache name
	for _, name := range slices.Sorted(maps.Keys(caches)) {
		p := caches[name].Path
		if other := at[p]; other != "" {
			bad("%scaches %s and %s have the same path %q", where, other, name, p)
		}
		at[p] = name
	}
}

// reservedPath is the reserved directory p is or is under: a kernel filesystem or one of the
// agent's mounts (api.ReservedPaths), or exactly the workspace (api.ReservedMounts). "" when
// there is none.
func reservedPath(p string) string {
	for _, r := range api.ReservedMounts {
		if p == r {
			return r
		}
	}
	for _, r := range api.ReservedPaths {
		if p == r || strings.HasPrefix(p, r+"/") {
			return r
		}
	}
	return ""
}

// jobCaches is a scope's job container caches: the project's, plus the scope's (same name: the
// scope's entry wins).
func jobCaches(p api.ProjectSpec, sc api.ScopeSpec) map[string]api.Cache {
	var caches map[string]api.Cache
	for _, m := range []map[string]api.Cache{p.Caches, sc.Caches} {
		if len(m) > 0 && caches == nil {
			caches = map[string]api.Cache{}
		}
		maps.Copy(caches, m)
	}
	return caches
}

// checkJobCaches checks what a job's containers mount: no two caches of the job container (the
// project's and the scope's, merged) or of one service share a path, and a cache name is per-job
// everywhere in the job or nowhere (one name is one volume in a job).
func checkJobCaches(bad func(string, ...any), where string, caches map[string]api.Cache, services map[string]api.Service) {
	samePath(bad, where+"job container: ", caches)
	for _, svc := range slices.Sorted(maps.Keys(services)) {
		samePath(bad, where+"service "+svc+": ", services[svc].Caches)
	}
	perJob := map[string]bool{}
	for name, c := range caches {
		perJob[name] = c.PerJob
	}
	for _, svc := range slices.Sorted(maps.Keys(services)) {
		for _, name := range slices.Sorted(maps.Keys(services[svc].Caches)) {
			pj := services[svc].Caches[name].PerJob
			if was, seen := perJob[name]; seen && was != pj {
				bad("%scache %s is per_job in one place and shared in another; use one name for each", where, name)
			}
			perJob[name] = pj
		}
	}
}

// JobTimeout is the timeout of a scope's jobs: the scope's, else the project's, else the default.
func JobTimeout(p api.ProjectSpec, sc api.ScopeSpec) time.Duration {
	timeout := DefaultTimeout
	for _, v := range []string{p.Timeout, sc.Timeout} {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			timeout = d
		}
	}
	return timeout
}

// checkReady checks a service's readiness check: exactly one kind, and sane values. Its timeout
// may not exceed the job's: the wait counts toward nothing else that would stop it.
func checkReady(bad func(string, ...any), where string, r api.Ready, jobTimeout time.Duration) {
	kinds := 0
	if r.TCP != 0 {
		kinds++
		if r.TCP < 1 || r.TCP > 65535 {
			bad("%sready.tcp %d must be a port from 1 to 65535", where, r.TCP)
		}
	}
	if r.HTTP != "" {
		kinds++
		u, err := url.Parse(r.HTTP)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("%sready.http %q must be an http:// or https:// URL, like http://localhost:8080/health", where, r.HTTP)
		}
	}
	if len(r.Command) > 0 {
		kinds++
		if strings.TrimSpace(r.Command[0]) == "" {
			bad("%sready.command must start with a program", where)
		}
	}
	if kinds != 1 {
		bad("%sready needs exactly one of tcp, http or command", where)
	}
	if r.Timeout != "" {
		if d, err := time.ParseDuration(r.Timeout); err == nil && d > jobTimeout {
			bad("%sready.timeout %s is longer than the job's timeout %s", where, r.Timeout, jobTimeout)
		} else {
			checkDuration(bad, where+"ready.timeout", r.Timeout)
		}
	}
	if r.Interval != "" {
		if d, err := time.ParseDuration(r.Interval); err == nil && d > 0 && d < api.MinReadyInterval {
			bad("%sready.interval %q must be at least %s", where, r.Interval, api.MinReadyInterval)
		} else {
			checkDuration(bad, where+"ready.interval", r.Interval)
		}
	}
}

func checkDuration(bad func(string, ...any), what, v string) {
	if d, err := time.ParseDuration(v); err != nil || d <= 0 {
		bad("%s %q must be a positive duration like 30m", what, v)
	}
}

// RenderYAML is the canonical text form of a spec, used for change detection and diffs.
func RenderYAML(s api.ProjectSpec) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Sprintf("# cannot render: %v\n", err)
	}
	return string(b)
}

// Resolve freezes a submission against a project version into the spec a machine runs, and returns
// the job's dedupe key ("" = never joined). Builds are keyed from in (ImageInputs).
func Resolve(p api.Project, req api.SubmitRequest, in ImageInputs) (api.JobSpec, string, error) {
	sc, ok := p.Spec.Scopes[req.Scope]
	if !ok {
		return api.JobSpec{}, "", api.E(api.CodeUnknownScope, "projects.get "+p.Name, "project %s has no scope %q (has: %s)",
			p.Name, req.Scope, strings.Join(slices.Sorted(maps.Keys(p.Spec.Scopes)), ", "))
	}
	command := sc.Command
	if req.Command != "" {
		if !sc.AllowCommand {
			return api.JobSpec{}, "", api.E(api.CodeCommandRefused, "use a scope with allow_command",
				"scope %s/%s does not allow a custom command", p.Name, req.Scope)
		}
		command = req.Command
	}
	if command == "" {
		return api.JobSpec{}, "", api.E(api.CodeBadRequest, "pass command", "scope %s/%s has no command; this scope needs one", p.Name, req.Scope)
	}

	timeout := JobTimeout(p.Spec, sc)
	outputsMax := int64(DefaultOutputsMax)
	if n, err := api.ParseSize(p.Spec.OutputsMax); p.Spec.OutputsMax != "" && err == nil {
		outputsMax = n
	}

	env := map[string]string{}
	for _, m := range []map[string]string{p.Spec.Env, sc.Env, req.Env} {
		maps.Copy(env, m)
	}
	// Services are frozen with their effective cost, so the agent's limits and the scheduler's
	// fit never depend on a default that might change later.
	var services map[string]api.Service
	if len(sc.Services) > 0 {
		services = make(map[string]api.Service, len(sc.Services))
		for name, svc := range sc.Services {
			c := svc.EffectiveCost()
			svc.Cost = &c
			svc.Env = maps.Clone(svc.Env)
			svc.Command = slices.Clone(svc.Command)
			svc.ImageBuild = nil // only ever set here, from build
			if svc.Build != nil {
				b, err := freezeBuild(orgOf(p), p.Name, *svc.Build, in, req.Commit)
				if err != nil {
					return api.JobSpec{}, "", err
				}
				svc.Build, svc.ImageBuild, svc.Image = nil, b, api.ImageRepo(orgOf(p), p.Name)
			}
			svc.Caches = maps.Clone(svc.Caches)
			if svc.Ready != nil { // frozen with its defaults, like the cost, and within the job's timeout (checked at apply since this version)
				r := svc.Ready.WithDefaults()
				if d, err := time.ParseDuration(r.Timeout); err != nil || d > timeout {
					r.Timeout = timeout.String()
				}
				svc.Ready = &r
			}
			services[name] = svc
		}
	}
	// Checked at apply too; again here for projects applied before those checks existed.
	caches := jobCaches(p.Spec, sc)
	var errs []string
	checkJobCaches(func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }, "", caches, sc.Services)
	if len(errs) > 0 {
		return api.JobSpec{}, "", api.E(api.CodeInvalidSpec, "fix the project's caches and apply it again", "%s", strings.Join(errs, "; "))
	}
	// The scope's image or build replaces the project's.
	image, build := p.Spec.Image, p.Spec.Build
	if sc.Image != "" || sc.Build != nil {
		image, build = sc.Image, sc.Build
	}
	var imageBuild *api.ImageBuild
	if build != nil {
		b, err := freezeBuild(orgOf(p), p.Name, *build, in, req.Commit)
		if err != nil {
			return api.JobSpec{}, "", err
		}
		image, imageBuild = api.ImageRepo(orgOf(p), p.Name), b
	}
	spec := api.JobSpec{
		Image:       image,
		ImageBuild:  imageBuild,
		Caches:      caches,
		Env:         env,
		Setup:       slices.Clone(p.Spec.Setup),
		Command:     command,
		Services:    services,
		Cost:        sc.Cost,
		Requires:    slices.Clone(sc.Requires),
		TimeoutSec:  int64(timeout / time.Second),
		OutputsMax:  outputsMax,
		Preemptible: sc.Preemptible || req.Preemptible,
	}

	var key string
	switch {
	case req.Handoff:
	case req.DedupeKey != nil:
		key = *req.DedupeKey
	default:
		key = DefaultDedupeKey(p.Name, req.Scope, req.Commit, req.Command, req.Env)
	}
	return spec, key, nil
}

// ShardCount is how many shards a submission runs as: the request's, within the scope's (or
// api.MaxShards for a scope that declares none), else the scope's. 1 or 0 is a plain job.
func ShardCount(sc api.ScopeSpec, req int) (int, error) {
	limit := api.MaxShards
	if sc.Shards > 0 {
		limit = sc.Shards
	}
	switch {
	case req < 0 || req > limit:
		return 0, api.E(api.CodeBadRequest, "pass shards between 1 and the scope's shards", "shards %d is out of range: this scope allows at most %d", req, limit)
	case req > 0:
		return req, nil
	}
	return sc.Shards, nil
}

// ApplyShard makes spec the job of one shard (1..shards) of a sharded run: its env says which,
// and the scope's shard_cost replaces the cost of the job container (the class stays).
func ApplyShard(spec *api.JobSpec, sc api.ScopeSpec, shard, shards int) {
	spec.Env = maps.Clone(spec.Env)
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env[api.EnvShard] = strconv.Itoa(shard)
	spec.Env[api.EnvShards] = strconv.Itoa(shards)
	if c := sc.ShardCost; c != nil {
		spec.Cost = api.Cost{CPUs: c.CPUs, Memory: c.Memory, Class: spec.Cost.Class}
	}
}

// GroupDedupeKey is the dedupe key of a sharded run: the plain key and the shard count.
func GroupDedupeKey(key string, shards int) string {
	if key == "" {
		return ""
	}
	return key + "/shards:" + strconv.Itoa(shards)
}

// DefaultDedupeKey is project/scope/commit, plus a hash of a custom command and a hash of the
// submission's env (the extra env on top of the project's and scope's, all keys in order) when
// either is given. Two submissions join only if they ask for the same run. Project and scope env
// change only with a new project version, which, like the image, does not split dedupe. Labels
// are metadata and never part of the key.
func DefaultDedupeKey(project, scope, commit, command string, env map[string]string) string {
	key := project + "/" + scope + "/" + commit
	if command != "" {
		sum := sha256.Sum256([]byte(command))
		key += "/" + hex.EncodeToString(sum[:])
	}
	if len(env) > 0 {
		key += "/env:" + envHash(env)
	}
	return key
}

// envHash hashes env in key order. Each key and value is length-prefixed, so no choice of
// characters in a value ("=", newlines, NUL) can make two different envs encode alike.
func envHash(env map[string]string) string {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(h, "%d:%s%d:%s", len(k), k, len(env[k]), env[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// settingDurations is every duration setting: its default and its valid range. Zero ("0") is
// valid for each one that can be turned off.
func settingDurations(s *api.Settings) []struct {
	name, def string
	v         *string
	min       time.Duration // least non-zero value
	off       bool          // "0" turns it off
	want      string
} {
	return []struct {
		name, def string
		v         *string
		min       time.Duration
		off       bool
		want      string
	}{
		{"lease_ttl", "30s", &s.LeaseTTL, time.Second, false, "a duration of at least 1s"},
		{"retention", "30d", &s.Retention, time.Hour, true, "0 (keep forever) or a duration of at least 1h, like 30d"},
		{"outputs_retention", "0", &s.OutputsRetention, time.Hour, true, "0 (keep outputs as long as the job) or a duration of at least 1h, like 7d"},
		{"reserve_after", "10m", &s.ReserveAfter, 0, true, "0 (off) or a duration like 10m"},
		{"starve_after", "10m", &s.StarveAfter, 0, true, "0 (off) or a duration like 10m"},
		{"hold_max", "15s", &s.HoldMax, 0, true, "0 (off) or a duration like 15s"},
		{"fair_halflife", "1h", &s.FairHalflife, 0, true, "0 (off) or a duration like 1h"},
		{"preempt_after", "2m", &s.PreemptAfter, 0, true, "0 (off) or a duration like 2m"},
		{"build_timeout", "30m", &s.BuildTimeout, time.Minute, false, "a duration of at least 1m, like 30m"},
		{"image_retention", "14d", &s.ImageRetention, time.Hour, true, "0 (keep every image) or a duration of at least 1h, like 14d"},
		{"approval_retention", "14d", &s.ApprovalRetention, time.Hour, true, "0 (keep every approval) or a duration of at least 1h, like 14d"},
		{"cache_ttl", "7d", &s.CacheTTL, time.Minute, true, "0 (no cache hits) or a duration of at least 1m, like 7d"},
	}
}

// sizeSetting is a size setting: its default, its least value and whether "0" turns its cap off.
type sizeSetting struct {
	name, def string
	v         *string
	min       int64
	off       bool
	want      string
}

// settingSizes is every size setting.
func settingSizes(s *api.Settings) []sizeSetting {
	return []sizeSetting{
		{"log_max", "32MiB", &s.LogMax, 64 << 10, false, "a size of at least 64KiB"},
		{"image_max", "8GiB", &s.ImageMax, 1 << 20, false, "a size of at least 1MiB"},
		{"images_total_max", "50GiB", &s.ImagesTotalMax, 1 << 20, true, "0 (no cap) or a size of at least 1MiB"},
		{"cache_sync_max", "20GiB", &s.CacheSyncMax, 1 << 20, true, "0 (no cap) or a size of at least 1MiB"},
		{"cache_entry_max", "1GiB", &s.CacheEntryMax, 1 << 20, false, "a size of at least 1MiB"},
		{"attachment_max", "25MiB", &s.AttachmentMax, 64 << 10, false, "a size of at least 64KiB, like 25MiB"},
		{"attachments_project_max", "2GiB", &s.AttachmentsProjectMax, 1 << 20, true, "0 (no cap) or a size of at least 1MiB"},
		{"attachments_total_max", "10GiB", &s.AttachmentsTotalMax, 1 << 20, true, "0 (no cap) or a size of at least 1MiB"},
		{"min_free_disk", "15GiB", &s.MinFreeDisk, 1 << 20, true, "0 (off) or a size of at least 1MiB, like 15GiB"},
	}
}

// InfraRetries is the infra_retries setting: how many more times a job that hit an
// infrastructure error runs, on other machines (0: off).
func InfraRetries(s api.Settings) int {
	if n := valid(s).InfraRetries; n != nil {
		return *n
	}
	return api.DefaultInfraRetries
}

// MinFreeDisk is the min_free_disk setting in bytes (0: off).
func MinFreeDisk(s api.Settings) int64 {
	n, _ := api.ParseSize(valid(s).MinFreeDisk)
	return n
}

// CacheSyncLimits are cache_sync_max (0: no cap) and cache_entry_max in bytes.
func CacheSyncLimits(s api.Settings) (total, entry int64) {
	n := valid(s)
	total, _ = api.ParseSize(n.CacheSyncMax)
	entry, _ = api.ParseSize(n.CacheEntryMax)
	return total, entry
}

// AttachmentLimits are the approval settings in bytes: one attachment, one project's, all
// (0: no cap).
func AttachmentLimits(s api.Settings) (one, project, total int64) {
	n := valid(s)
	one, _ = api.ParseSize(n.AttachmentMax)
	project, _ = api.ParseSize(n.AttachmentsProjectMax)
	total, _ = api.ParseSize(n.AttachmentsTotalMax)
	return one, project, total
}

// ApprovalRetention is the approval_retention setting (0 keeps every approval).
func ApprovalRetention(s api.Settings) time.Duration { return duration(valid(s).ApprovalRetention) }

func CacheTTL(s api.Settings) time.Duration { return duration(valid(s).CacheTTL) }

// settingNumbers is every numeric setting: its default and its valid range. A zero value takes
// the default.
func settingNumbers(s *api.Settings) []struct {
	name    string
	v       any // *int or *float64
	def     float64
	lo, hi  float64
	meaning string
} {
	return []struct {
		name    string
		v       any
		def     float64
		lo, hi  float64
		meaning string
	}{
		{"max_attempts", &s.MaxAttempts, 2, 1, math.MaxInt32, ">= 1"},
		{"profile_window", &s.ProfileWindow, DefaultProfileWindow, -1, 1000, "-1 (off) or 1..1000"},
		{"memory_headroom", &s.MemoryHeadroom, 1.2, 1, 10, "between 1 and 10"},
		{"cpu_overcommit", &s.CPUOvercommit, 1.25, 1, 4, "between 1 (off) and 4"},
		{"pack_window", &s.PackWindow, 8, 1, 100, "1 (first fit) to 100"},
		{"image_keep", &s.ImageKeep, 3, 1, 1000, "1..1000"},
	}
}

// NormalizeSettings fills defaults and validates.
func NormalizeSettings(s api.Settings) (api.Settings, error) {
	if s.Limits == nil {
		s.Limits = map[string]int{}
	}
	if s.Backfill == "" {
		s.Backfill = "on"
	}
	if s.JoinRequests == "" {
		s.JoinRequests = "on"
	}
	if s.AgentUpgrades == "" {
		s.AgentUpgrades = "on"
	}
	if s.UpgradeParallel == 0 {
		s.UpgradeParallel = 1
	}
	if s.RespectHostMemory == "" {
		s.RespectHostMemory = "on"
	}
	for _, sz := range settingSizes(&s) {
		if *sz.v == "" {
			*sz.v = sz.def
		}
	}
	var errs []string
	if s.MemoryLimitFactor == nil { // absent takes the default; 0 is a value (declared limits)
		f := api.DefaultMemoryLimitFactor
		s.MemoryLimitFactor = &f
	} else if f := *s.MemoryLimitFactor; f != 0 && (f < 1 || f > 10) {
		errs = append(errs, fmt.Sprintf("memory_limit_factor %g must be 0 (declared limits) or between 1 and 10", f))
	}
	if s.InfraRetries == nil { // absent takes the default; 0 is a value (off)
		n := api.DefaultInfraRetries
		s.InfraRetries = &n
	} else if n := *s.InfraRetries; n < 0 || n > 10 {
		errs = append(errs, fmt.Sprintf("infra_retries %d must be 0 (off) to 10", n))
	}
	for _, d := range settingDurations(&s) {
		if *d.v == "" {
			*d.v = d.def
		}
		if v, err := api.ParseDuration(*d.v); err != nil || v < 0 || (v == 0 && !d.off) || (v > 0 && v < d.min) {
			errs = append(errs, fmt.Sprintf("%s %q must be %s", d.name, *d.v, d.want))
		}
	}
	for _, n := range settingNumbers(&s) {
		var v float64
		switch p := n.v.(type) {
		case *int:
			if *p == 0 {
				*p = int(n.def)
			}
			v = float64(*p)
		case *float64:
			if *p == 0 {
				*p = n.def
			}
			v = *p
		}
		if v < n.lo || v > n.hi || (n.lo < 0 && v == 0) {
			errs = append(errs, fmt.Sprintf("%s %g must be %s", n.name, v, n.meaning))
		}
	}
	if s.Backfill != "on" && s.Backfill != "off" {
		errs = append(errs, fmt.Sprintf("backfill %q must be on or off", s.Backfill))
	}
	if s.JoinRequests != "on" && s.JoinRequests != "off" {
		errs = append(errs, fmt.Sprintf("join_requests %q must be on or off", s.JoinRequests))
	}
	if s.AgentUpgrades != "on" && s.AgentUpgrades != "off" {
		errs = append(errs, fmt.Sprintf("agent_upgrades %q must be on or off", s.AgentUpgrades))
	}
	if s.UpgradeParallel < 1 {
		errs = append(errs, fmt.Sprintf("upgrade_parallel %d must be at least 1", s.UpgradeParallel))
	}
	if s.RespectHostMemory != "on" && s.RespectHostMemory != "off" {
		errs = append(errs, fmt.Sprintf("respect_host_memory %q must be on or off", s.RespectHostMemory))
	}
	for _, sz := range settingSizes(&s) {
		if n, err := api.ParseSize(*sz.v); err != nil || (n == 0 && !sz.off) || (n != 0 && n < sz.min) {
			errs = append(errs, fmt.Sprintf("%s %q must be %s", sz.name, *sz.v, sz.want))
		}
	}
	for _, l := range s.BuildLabels {
		if !ValidName(l) {
			errs = append(errs, fmt.Sprintf("build_labels: %q is not a label", l))
		}
	}
	for class, n := range s.Limits {
		if !ValidName(class) || n < 0 {
			errs = append(errs, fmt.Sprintf("limit %s=%d: class must be a valid name and the limit >= 0", class, n))
		}
	}
	if s.QuietExtra != nil {
		q := *s.QuietExtra // the caller's stays as it was
		if q.HostFreeAfter == "" {
			q.HostFreeAfter = "0"
		}
		s.QuietExtra = &q
		errs = append(errs, quietExtraErrs(q)...)
	}
	if len(errs) > 0 {
		return s, api.E(api.CodeBadRequest, "settings.get", "%s", strings.Join(errs, "; "))
	}
	return s, nil
}

// quietExtraMax caps quiet_extra's max: a few extras on one host at most.
const quietExtraMax = 16

func quietExtraErrs(q api.QuietExtra) []string {
	var errs []string
	if !ValidName(q.Class) {
		errs = append(errs, fmt.Sprintf("quiet_extra class %q must be a valid name", q.Class))
	}
	if len(q.Machines) == 0 {
		errs = append(errs, "quiet_extra machines must name at least one machine")
	}
	for _, m := range q.Machines {
		if !ValidName(m) {
			errs = append(errs, fmt.Sprintf("quiet_extra machines: %q is not a machine name", m))
		}
	}
	if q.Max < 2 || q.Max > quietExtraMax {
		errs = append(errs, fmt.Sprintf("quiet_extra max %d must be 2..%d (the most of the class running on such a machine)", q.Max, quietExtraMax))
	}
	if !(q.Load1Below > 0) {
		errs = append(errs, fmt.Sprintf("quiet_extra load1_below %g must be above 0", q.Load1Below))
	}
	if _, err := api.ParseSize(q.HostFreeAfter); err != nil {
		errs = append(errs, fmt.Sprintf("quiet_extra host_free_after %q must be a size, e.g. 10GiB", q.HostFreeAfter))
	}
	return errs
}

// valid returns s normalized, or the defaults if s does not validate (stored settings always
// do: PutSettings normalizes them).
func valid(s api.Settings) api.Settings {
	n, err := NormalizeSettings(s)
	if err != nil {
		n, _ = NormalizeSettings(api.Settings{})
	}
	return n
}

// duration parses a setting NormalizeSettings accepted.
func duration(v string) time.Duration {
	d, _ := api.ParseDuration(v)
	return d
}

// LeaseTTL returns the settings' lease TTL.
func LeaseTTL(s api.Settings) time.Duration { return duration(valid(s).LeaseTTL) }

// LogMax returns the settings' per-job log cap in bytes.
func LogMax(s api.Settings) int64 {
	n, _ := api.ParseSize(valid(s).LogMax)
	return n
}

// Retention returns how long finished jobs are kept; 0 means forever.
func Retention(s api.Settings) time.Duration { return duration(valid(s).Retention) }

// OutputsRetention returns how long finished jobs' outputs are kept, and those of jobs that may
// still answer later ones from the result cache; 0 means as long as the job.
func OutputsRetention(s api.Settings) (keep, cached time.Duration) {
	if keep = duration(valid(s).OutputsRetention); keep == 0 {
		return 0, 0
	}
	return keep, max(keep, CacheTTL(s))
}

// DefaultProfileWindow is how many recent measured runs a usage profile keeps by default.
const DefaultProfileWindow = 20

// Sched is the scheduling part of the settings, parsed.
type Sched struct {
	sched.Policy
	ProfileWindow  int // runs an estimate learns from; -1: learning off
	MemoryHeadroom float64
	// MemoryLimitFactor scales a container's share of the scheduling cost into its hard limit;
	// 0: declared limits.
	MemoryLimitFactor float64
	FairHalflife      time.Duration // 0: fair share off
	MinFreeDisk       int64         // bytes; 0: off
}

// ReadsHost reports whether decisions read the hosts' memory samples (respect_host_memory or
// quiet_extra).
func (s Sched) ReadsHost() bool { return s.HostMemory || s.QuietExtra != nil }

// Learning reports whether costs are learned from measured runs.
func (s Sched) Learning() bool { return s.ProfileWindow > 0 }

// SchedSettings parses the scheduling settings.
func SchedSettings(s api.Settings) Sched {
	n := valid(s)
	return Sched{
		Policy: sched.Policy{
			Limits:        n.Limits,
			CPUOvercommit: n.CPUOvercommit,
			PackWindow:    n.PackWindow,
			HoldMax:       duration(n.HoldMax),
			StarveAfter:   duration(n.StarveAfter),
			ReserveAfter:  duration(n.ReserveAfter),
			PreemptAfter:  duration(n.PreemptAfter),
			Backfill:      n.Backfill == "on",
			HostMemory:    n.RespectHostMemory == "on",
			QuietExtra:    quietExtra(n.QuietExtra),
		},
		ProfileWindow:     n.ProfileWindow,
		MemoryHeadroom:    n.MemoryHeadroom,
		MemoryLimitFactor: *n.MemoryLimitFactor,
		FairHalflife:      duration(n.FairHalflife),
		MinFreeDisk:       MinFreeDisk(n),
	}
}

// quietExtra is the quiet_extra setting for the scheduler, nil when off.
func quietExtra(q *api.QuietExtra) *sched.QuietExtra {
	if q == nil {
		return nil
	}
	free, _ := api.ParseSize(q.HostFreeAfter)
	return &sched.QuietExtra{Class: q.Class, Machines: q.Machines, Max: q.Max, Load1Below: q.Load1Below, FreeAfter: free}
}

// ProfileKey names the usage profile a job's runs feed: project/scope, plus 12 hex digits of
// the command's hash when the submission brought its own command (allow_command scopes).
func ProfileKey(project, scope, command string) string {
	key := project + "/" + scope
	if command != "" {
		sum := sha256.Sum256([]byte(command))
		key += "/" + hex.EncodeToString(sum[:6])
	}
	return key
}

// ShardProfileKey is the usage profile of one shard of a run of `shards`: separate from the
// scope's unsharded runs, and from runs split another way.
func ShardProfileKey(key string, shards int) string {
	if shards < 2 {
		return key
	}
	return key + "#" + strconv.Itoa(shards)
}

// FairKey is the fairness key of a job: its requester label, else its agent session (the
// session label, per token, as agents.list groups them), else the submitting token's name. So
// agent sessions sharing one token each get their own share.
func FairKey(labels map[string]string, actor string) string {
	if r := labels["requester"]; r != "" {
		return "requester:" + r
	}
	if s := labels[api.LabelSession]; s != "" {
		return "session:" + s + "/token:" + actor
	}
	return "token:" + actor
}

// SupersedeKey is what a job stores to be superseded by: a hash of the submitter (folded as
// SameSubmitter compares), the submission's supersede key, and the project, scope, custom command
// and extra env (DefaultDedupeKey without the commit). "" when the submission gives no key or is
// a hand-off. Two submissions supersede one another only when all of these match.
func SupersedeKey(actor string, req api.SubmitRequest) string {
	if req.SupersedeKey == "" || req.Handoff {
		return ""
	}
	h := sha256.New()
	for _, part := range []string{api.FoldName(actor), req.SupersedeKey, DefaultDedupeKey(req.Project, req.Scope, "", req.Command, req.Env)} {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ParseSpec reads a ProjectSpec from YAML (or JSON) and rejects unknown fields. A top-level
// `limits:` (as in the documented example) is a server setting, not part of the project: it is
// dropped and returned, so the caller can point to the settings instead of failing.
func ParseSpec(b []byte) (api.ProjectSpec, map[string]string, error) {
	var spec api.ProjectSpec
	var limits map[string]string
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return spec, nil, api.E(api.CodeInvalidSpec, "", "%v", err)
	}
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		m := doc.Content[0]
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value != "limits" {
				continue
			}
			_ = m.Content[i+1].Decode(&limits)
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			break
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return spec, limits, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(out))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil && !errors.Is(err, io.EOF) {
		return spec, limits, api.E(api.CodeInvalidSpec, "", "%v", err)
	}
	return spec, limits, nil
}

// JobText is a submission's text for people: title, description, branch and repo.
type JobText struct{ Title, Description, Branch, Repo string }

// JobContext validates and normalizes a submission's text: the title is trimmed and must be one
// line of at most api.TitleMax characters; the description is markdown of at most
// api.DescriptionMax bytes (line endings normalized to \n, trailing whitespace trimmed); branch
// and repo are trimmed, at most api.BranchMax bytes, without control characters.
func JobContext(req api.SubmitRequest) (JobText, error) {
	jt := JobText{Title: strings.TrimSpace(req.Title), Branch: strings.TrimSpace(req.Branch), Repo: strings.TrimSpace(req.Repo)}
	if strings.ContainsAny(jt.Title, "\r\n") {
		return jt, api.E(api.CodeBadRequest, "put details in description", "title must be one line")
	}
	if n := utf8.RuneCountInString(jt.Title); n > api.TitleMax {
		return jt, api.E(api.CodeBadRequest, "shorten the title; put details in description",
			"title is %d characters, at most %d", n, api.TitleMax)
	}
	if !utf8.ValidString(jt.Title) || !utf8.ValidString(req.Description) {
		return jt, api.E(api.CodeBadRequest, "", "title and description must be UTF-8")
	}
	jt.Description = strings.TrimRight(strings.ReplaceAll(req.Description, "\r\n", "\n"), " \t\r\n")
	if len(jt.Description) > api.DescriptionMax {
		return jt, api.E(api.CodeBadRequest, "shorten the description; link to the details instead",
			"description is %d bytes, at most %d", len(jt.Description), api.DescriptionMax)
	}
	for name, v := range map[string]string{"branch": jt.Branch, "repo": jt.Repo} {
		if len(v) > api.BranchMax || !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl) {
			return jt, api.E(api.CodeBadRequest, "", "%s must be UTF-8 without control characters, at most %d bytes", name, api.BranchMax)
		}
	}
	return jt, nil
}
