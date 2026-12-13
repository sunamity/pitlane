package api

import (
	"maps"
	"strings"
)

// Redacted replaces each env value a read-only caller is shown (architecture §6): the keys
// stay, the values do not.
const Redacted = "••••"

// SeesSecrets reports whether a caller with scopes sees env values: submit and above do; read
// does not.
func SeesSecrets(scopes []string) bool { return ScopeAllows(scopes, ScopeSubmit) }

func redactEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k := range env {
		out[k] = Redacted
	}
	return out
}

func redactServices(svcs map[string]Service) map[string]Service {
	if svcs == nil {
		return nil
	}
	out := maps.Clone(svcs)
	for name, svc := range out {
		svc.Env = redactEnv(svc.Env)
		out[name] = svc
	}
	return out
}

// RedactSpec returns the spec with every env value (project, scope and service) replaced by
// Redacted. The spec passed in is not changed.
func RedactSpec(s ProjectSpec) ProjectSpec {
	s.Env = redactEnv(s.Env)
	if s.Scopes != nil {
		scopes := make(map[string]ScopeSpec, len(s.Scopes))
		for name, sc := range s.Scopes {
			sc.Env = redactEnv(sc.Env)
			sc.Services = redactServices(sc.Services)
			scopes[name] = sc
		}
		s.Scopes = scopes
	}
	return s
}

// RedactJob returns the job with its env values (and services' env values) replaced by
// Redacted, and the env hash of a default dedupe key removed. The job passed in is not changed.
func RedactJob(j Job) Job {
	j.Spec.Env = redactEnv(j.Spec.Env)
	j.Spec.Services = redactServices(j.Spec.Services)
	if before, _, ok := strings.Cut(j.DedupeKey, "/env:"); ok {
		j.DedupeKey = before + "/env:" + Redacted
	}
	if j.Fingerprint != "" {
		j.Fingerprint = Redacted
	}
	return j
}

// joinRequestEvents carry a join request's verification code and source address, which only
// admins (who approve requests) see.
var joinRequestEvents = map[string]bool{EvMachineRequested: true, EvMachineApproved: true, EvMachineRejected: true}

// RedactEvent returns the event as a caller with scopes sees it: below admin, a join request
// event's verification code and source address are replaced by Redacted. The event passed in
// is not changed.
func RedactEvent(ev Event, scopes []string) Event {
	if !joinRequestEvents[ev.Type] || ScopeAllows(scopes, ScopeAdmin) {
		return ev
	}
	ev.Data = maps.Clone(ev.Data)
	for _, k := range []string{"verify", "source"} {
		if _, ok := ev.Data[k]; ok {
			ev.Data[k] = Redacted
		}
	}
	return ev
}
