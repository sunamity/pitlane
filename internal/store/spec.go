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
	spec := api.JobSpec{
		Image:      p.Spec.Image,
		Caches:     maps.Clone(p.Spec.Caches),
		Env:        env,
		Setup:      slices.Clone(p.Spec.Setup),
		Command:    command,
		Services:   maps.Clone(sc.Services),
		Cost:       sc.Cost,
		Requires:   slices.Clone(sc.Requires),
		TimeoutSec: int64(timeout / time.Second),
		OutputsMax: outputsMax,
	}

	var key string
	switch {
	case req.Handoff:
	case req.DedupeKey != nil:
		key = *req.DedupeKey
	default:
		key = p.Name + "/" + req.Scope + "/" + req.Commit
		if req.Command != "" {
			sum := sha256.Sum256([]byte(req.Command))
			key += "/" + hex.EncodeToString(sum[:])
		}
	}
	return spec, key, nil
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
	var errs []string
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
