package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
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
	if strings.TrimSpace(s.Image) == "" {
		bad("image is required")
	}
	if s.Timeout != "" {
		checkDuration(bad, "timeout", s.Timeout)
	}
	if s.OutputsMax != "" {
		if _, err := api.ParseSize(s.OutputsMax); err != nil {
			bad("outputs_max: %v", err)
		}
	}
	for name, path := range s.Caches {
		if !ValidName(name) {
			bad("cache name %q is invalid", name)
		}
		if !strings.HasPrefix(path, "/") {
			bad("cache %s: path %q must be absolute", name, path)
		}
	}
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
		if sc.Cost.CPUs <= 0 {
			bad("scope %s: cost.cpus must be > 0", name)
		}
		if m, err := api.ParseSize(sc.Cost.Memory); err != nil || m <= 0 {
			bad("scope %s: cost.memory %q must be a size like 4GiB", name, sc.Cost.Memory)
		}
		if sc.Cost.Class != "" && !ValidName(sc.Cost.Class) {
			bad("scope %s: cost.class %q is invalid", name, sc.Cost.Class)
		}
		if sc.Timeout != "" {
			checkDuration(bad, "scope "+name+": timeout", sc.Timeout)
		}
		for svc, def := range sc.Services {
			if !ValidName(svc) {
				bad("scope %s: service name %q is invalid", name, svc)
			}
			if strings.TrimSpace(def.Image) == "" {
				bad("scope %s: service %s needs an image", name, svc)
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
		}
	}
	if len(errs) > 0 {
		return api.E(api.CodeInvalidSpec, "fix the spec and apply again", "%s", strings.Join(errs, "; "))
	}
	return nil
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
// the job's dedupe key ("" = never joined).
func Resolve(p api.Project, req api.SubmitRequest) (api.JobSpec, string, error) {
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

	timeout := DefaultTimeout
	for _, v := range []string{p.Spec.Timeout, sc.Timeout} {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			timeout = d
		}
	}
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
			services[name] = svc
		}
	}
	spec := api.JobSpec{
		Image:       p.Spec.Image,
		Caches:      maps.Clone(p.Spec.Caches),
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

// NormalizeSettings fills defaults and validates.
func NormalizeSettings(s api.Settings) (api.Settings, error) {
	if s.Limits == nil {
		s.Limits = map[string]int{}
	}
	if s.LeaseTTL == "" {
		s.LeaseTTL = "30s"
	}
	if s.MaxAttempts == 0 {
		s.MaxAttempts = 2
	}
	if s.LogMax == "" {
		s.LogMax = "32MiB"
	}
	if s.Retention == "" {
		s.Retention = "30d"
	}
	if s.ReserveAfter == "" {
		s.ReserveAfter = "10m"
	}
	if s.ProfileWindow == 0 {
		s.ProfileWindow = DefaultProfileWindow
	}
	if s.MemoryHeadroom == 0 {
		s.MemoryHeadroom = 1.2
	}
	if s.CPUOvercommit == 0 {
		s.CPUOvercommit = 1.25
	}
	if s.PackWindow == 0 {
		s.PackWindow = 8
	}
	if s.HoldMax == "" {
		s.HoldMax = "15s"
	}
	if s.FairHalflife == "" {
		s.FairHalflife = "1h"
	}
	if s.PreemptAfter == "" {
		s.PreemptAfter = "2m"
	}
	if s.Backfill == "" {
		s.Backfill = "on"
	}
	var errs []string
	if s.ProfileWindow < -1 || s.ProfileWindow > 1000 {
		errs = append(errs, fmt.Sprintf("profile_window %d must be -1 (off) or 1..1000", s.ProfileWindow))
	}
	if s.MemoryHeadroom < 1 || s.MemoryHeadroom > 10 {
		errs = append(errs, fmt.Sprintf("memory_headroom %g must be between 1 and 10", s.MemoryHeadroom))
	}
	if s.CPUOvercommit < 1 || s.CPUOvercommit > 4 {
		errs = append(errs, fmt.Sprintf("cpu_overcommit %g must be between 1 (off) and 4", s.CPUOvercommit))
	}
	if s.PackWindow < 1 || s.PackWindow > 100 {
		errs = append(errs, fmt.Sprintf("pack_window %d must be 1 (first fit) to 100", s.PackWindow))
	}
	for name, v := range map[string]string{"hold_max": s.HoldMax, "fair_halflife": s.FairHalflife, "preempt_after": s.PreemptAfter} {
		if d, err := api.ParseDuration(v); err != nil || d < 0 {
			errs = append(errs, fmt.Sprintf("%s %q must be 0 (off) or a duration like 15s", name, v))
		}
	}
	if s.Backfill != "on" && s.Backfill != "off" {
		errs = append(errs, fmt.Sprintf("backfill %q must be on or off", s.Backfill))
	}
	if n, err := api.ParseSize(s.LogMax); err != nil || n < 64<<10 {
		errs = append(errs, fmt.Sprintf("log_max %q must be a size of at least 64KiB", s.LogMax))
	}
	if d, err := api.ParseDuration(s.Retention); err != nil || (d != 0 && d < time.Hour) {
		errs = append(errs, fmt.Sprintf("retention %q must be 0 (keep forever) or a duration of at least 1h, like 30d", s.Retention))
	}
	if d, err := api.ParseDuration(s.ReserveAfter); err != nil || d < 0 {
		errs = append(errs, fmt.Sprintf("reserve_after %q must be 0 (off) or a duration like 10m", s.ReserveAfter))
	}
	if d, err := time.ParseDuration(s.LeaseTTL); err != nil || d < time.Second {
		errs = append(errs, fmt.Sprintf("lease_ttl %q must be a duration of at least 1s", s.LeaseTTL))
	}
	if s.MaxAttempts < 1 {
		errs = append(errs, "max_attempts must be >= 1")
	}
	for class, n := range s.Limits {
		if !ValidName(class) || n < 0 {
			errs = append(errs, fmt.Sprintf("limit %s=%d: class must be a valid name and the limit >= 0", class, n))
		}
	}
	if len(errs) > 0 {
		return s, api.E(api.CodeBadRequest, "settings.get", "%s", strings.Join(errs, "; "))
	}
	return s, nil
}

// LeaseTTL returns the settings' lease TTL (defaulting on garbage, which NormalizeSettings rejects).
func LeaseTTL(s api.Settings) time.Duration {
	if d, err := time.ParseDuration(s.LeaseTTL); err == nil && d >= time.Second {
		return d
	}
	return 30 * time.Second
}

// LogMax returns the settings' per-job log cap in bytes (default 32MiB).
func LogMax(s api.Settings) int64 {
	if n, err := api.ParseSize(s.LogMax); err == nil && n >= 64<<10 {
		return n
	}
	return 32 << 20
}

// Retention returns how long finished jobs are kept; 0 means forever.
func Retention(s api.Settings) time.Duration {
	if d, err := api.ParseDuration(s.Retention); err == nil && (d == 0 || d >= time.Hour) {
		return d
	}
	return 30 * 24 * time.Hour
}

// ReserveAfter returns how long a job may wait before the scheduler reserves a machine for it;
// 0 means never.
func ReserveAfter(s api.Settings) time.Duration {
	if d, err := api.ParseDuration(s.ReserveAfter); err == nil && d >= 0 {
		return d
	}
	return 10 * time.Minute
}

// DefaultProfileWindow is how many recent successful runs a usage profile keeps by default.
const DefaultProfileWindow = 20

// Sched is the scheduling part of the settings, parsed. Garbage (which NormalizeSettings
// rejects) falls back to the defaults.
type Sched struct {
	Limits         map[string]int
	ReserveAfter   time.Duration
	ProfileWindow  int // 0 = learning off
	MemoryHeadroom float64
	CPUOvercommit  float64
	PackWindow     int
	HoldMax        time.Duration
	FairHalflife   time.Duration
	PreemptAfter   time.Duration
	Backfill       bool
}

// SchedSettings parses the scheduling settings.
func SchedSettings(s api.Settings) Sched {
	n, _ := NormalizeSettings(s)
	dur := func(v string, def time.Duration) time.Duration {
		if d, err := api.ParseDuration(v); err == nil && d >= 0 {
			return d
		}
		return def
	}
	out := Sched{
		Limits:         n.Limits,
		ReserveAfter:   ReserveAfter(n),
		ProfileWindow:  n.ProfileWindow,
		MemoryHeadroom: n.MemoryHeadroom,
		CPUOvercommit:  n.CPUOvercommit,
		PackWindow:     n.PackWindow,
		HoldMax:        dur(n.HoldMax, 15*time.Second),
		FairHalflife:   dur(n.FairHalflife, time.Hour),
		PreemptAfter:   dur(n.PreemptAfter, 2*time.Minute),
		Backfill:       n.Backfill != "off",
	}
	if out.ProfileWindow < 0 || out.ProfileWindow > 1000 {
		out.ProfileWindow = 0
	}
	if out.MemoryHeadroom < 1 || out.MemoryHeadroom > 10 {
		out.MemoryHeadroom = 1.2
	}
	if out.CPUOvercommit < 1 || out.CPUOvercommit > 4 {
		out.CPUOvercommit = 1.25
	}
	if out.PackWindow < 1 || out.PackWindow > 100 {
		out.PackWindow = 8
	}
	return out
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

// FairKey is the fairness key of a job: its requester label, else the submitting token's name.
func FairKey(labels map[string]string, actor string) string {
	if r := labels["requester"]; r != "" {
		return "requester:" + r
	}
	return "token:" + actor
}
