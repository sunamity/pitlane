package store

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func validSpec() api.ProjectSpec {
	return api.ProjectSpec{
		Project: "example",
		Image:   "registry.example.com/test:1",
		Env:     map[string]string{"CI": "true", "A": "project"},
		Scopes: map[string]api.ScopeSpec{
			"unit": {Command: "make test", Cost: api.Cost{CPUs: 2, Memory: "4GiB"}, Env: map[string]string{"A": "scope"}},
			"run":  {AllowCommand: true, Cost: api.Cost{CPUs: 1, Memory: "1GiB"}, Timeout: "5m"},
		},
	}
}

func TestValidateSpec(t *testing.T) {
	if err := ValidateSpec(validSpec()); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	bad := api.ProjectSpec{
		Project: "Bad Name",
		Timeout: "soon",
		Scopes: map[string]api.ScopeSpec{
			"x": {Cost: api.Cost{CPUs: 0, Memory: "lots"}, Services: map[string]api.Service{"db": {},
				"web": {Image: "web:1", Cost: &api.Cost{CPUs: 0, Memory: "big", Class: "full"}}}},
		},
	}
	err := ValidateSpec(bad)
	if !api.IsCode(err, api.CodeInvalidSpec) {
		t.Fatalf("want invalid_spec, got %v", err)
	}
	for _, want := range []string{"project name", "needs an image or a build", "timeout", "command or allow_command", "cpus", "memory", "service db",
		"service web: cost.cpus", "service web: cost.memory", "service web: cost.class"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q: %v", want, err)
		}
	}
	noScopes := validSpec()
	noScopes.Scopes = nil
	if err := ValidateSpec(noScopes); err == nil || !strings.Contains(err.Error(), "at least one scope") {
		t.Errorf("no scopes: %v", err)
	}
}

func TestResolve(t *testing.T) {
	p := api.Project{Name: "example", Version: 3, Spec: validSpec()}
	commit := strings.Repeat("a", 40)

	spec, key, err := Resolve(p, api.SubmitRequest{Project: "example", Scope: "unit", Commit: commit, Env: map[string]string{"B": "submit"}}, ImageInputs{})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Command != "make test" || spec.TimeoutSec != 3600 || spec.OutputsMax != 1<<20 {
		t.Errorf("defaults: %+v", spec)
	}
	if spec.Env["A"] != "scope" || spec.Env["B"] != "submit" || spec.Env["CI"] != "true" {
		t.Errorf("env merge: %v", spec.Env)
	}
	if !strings.HasPrefix(key, "example/unit/"+commit+"/env:") {
		t.Errorf("key %q", key)
	}
	if _, plain, _ := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: commit}, ImageInputs{}); plain != "example/unit/"+commit {
		t.Errorf("key without submit env %q", plain)
	}

	if _, _, err := Resolve(p, api.SubmitRequest{Scope: "unit", Command: "rm -rf /"}, ImageInputs{}); !api.IsCode(err, api.CodeCommandRefused) {
		t.Errorf("custom command on fixed scope: %v", err)
	}
	if _, _, err := Resolve(p, api.SubmitRequest{Scope: "nope"}, ImageInputs{}); !api.IsCode(err, api.CodeUnknownScope) {
		t.Errorf("unknown scope: %v", err)
	}
	if _, _, err := Resolve(p, api.SubmitRequest{Scope: "run"}, ImageInputs{}); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("allow_command scope without command: %v", err)
	}

	s1, k1, _ := Resolve(p, api.SubmitRequest{Scope: "run", Commit: commit, Command: "go test ./a"}, ImageInputs{})
	_, k2, _ := Resolve(p, api.SubmitRequest{Scope: "run", Commit: commit, Command: "go test ./b"}, ImageInputs{})
	if k1 == k2 || !strings.HasPrefix(k1, "example/run/"+commit+"/") {
		t.Errorf("custom command keys %q %q", k1, k2)
	}
	if s1.TimeoutSec != 300 {
		t.Errorf("scope timeout: %d", s1.TimeoutSec)
	}

	empty := ""
	if _, k, _ := Resolve(p, api.SubmitRequest{Scope: "unit", DedupeKey: &empty}, ImageInputs{}); k != "" {
		t.Errorf("explicit empty key: %q", k)
	}
	custom := "mine"
	if _, k, _ := Resolve(p, api.SubmitRequest{Scope: "unit", DedupeKey: &custom}, ImageInputs{}); k != "mine" {
		t.Errorf("explicit key: %q", k)
	}
	if _, k, _ := Resolve(p, api.SubmitRequest{Scope: "unit", Handoff: true, DedupeKey: &custom}, ImageInputs{}); k != "" {
		t.Errorf("handoff key: %q", k)
	}
}

func TestUnifiedDiff(t *testing.T) {
	if d := UnifiedDiff("a", "b", "x\n", "x\n"); d != "" {
		t.Fatalf("equal texts: %q", d)
	}
	a := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"
	b := "1\n2\nthree\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n"
	got := UnifiedDiff("old", "new", a, b)
	want := "--- old\n+++ new\n" +
		"@@ -1,6 +1,6 @@\n 1\n 2\n-3\n+three\n 4\n 5\n 6\n" +
		"@@ -10,3 +10,4 @@\n 10\n 11\n 12\n+13\n"
	if got != want {
		t.Fatalf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := UnifiedDiff("/dev/null", "new", "", "a\nb\n"); got != "--- /dev/null\n+++ new\n@@ -0,0 +1,2 @@\n+a\n+b\n" {
		t.Fatalf("from empty:\n%s", got)
	}
}

func TestNormalizeSettings(t *testing.T) {
	s, err := NormalizeSettings(api.Settings{})
	if err != nil || s.LeaseTTL != "30s" || s.MaxAttempts != 2 || s.Limits == nil {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	if _, err := NormalizeSettings(api.Settings{LeaseTTL: "10ms"}); err == nil {
		t.Error("tiny ttl accepted")
	}
	if _, err := NormalizeSettings(api.Settings{Limits: map[string]int{"full": -1}}); err == nil {
		t.Error("negative limit accepted")
	}
	if s.StarveAfter != "10m" || s.CPUOvercommit != 1.25 || s.PackWindow != 8 || s.ProfileWindow != DefaultProfileWindow || s.Backfill != "on" {
		t.Errorf("scheduling defaults: %+v", s)
	}
	for _, bad := range []api.Settings{{StarveAfter: "-1m"}, {LeaseTTL: "0"}, {Retention: "10m"}, {ProfileWindow: -2},
		{CPUOvercommit: 0.5}, {PackWindow: 101}, {MemoryHeadroom: 11}, {Backfill: "maybe"}, {MaxAttempts: -1}} {
		if _, err := NormalizeSettings(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	for _, off := range []api.Settings{{StarveAfter: "0"}, {Retention: "0"}, {ProfileWindow: -1}, {PreemptAfter: "0"}} {
		if _, err := NormalizeSettings(off); err != nil {
			t.Errorf("off rejected: %+v: %v", off, err)
		}
	}
}

func TestSchedSettings(t *testing.T) {
	s := SchedSettings(api.Settings{StarveAfter: "5m", ProfileWindow: -1, PackWindow: 1})
	if s.StarveAfter != 5*time.Minute || s.ReserveAfter != 10*time.Minute || s.Learning() || s.PackWindow != 1 || !s.Backfill ||
		s.HoldMax != 15*time.Second || s.FairHalflife != time.Hour {
		t.Fatalf("%+v", s)
	}
	if d := SchedSettings(api.Settings{StarveAfter: "garbage", PackWindow: 3}); d.PackWindow != 8 || d.StarveAfter != 10*time.Minute {
		t.Fatalf("invalid settings fall back to the defaults: %+v", d)
	}
	if LeaseTTL(api.Settings{LeaseTTL: "1m"}) != time.Minute || Retention(api.Settings{Retention: "0"}) != 0 || LogMax(api.Settings{}) != 32<<20 {
		t.Fatal("helpers")
	}
}

func TestDedupeKeyEnv(t *testing.T) {
	p := api.Project{Name: "example", Version: 1, Spec: validSpec()}
	commit := strings.Repeat("b", 40)
	key := func(env map[string]string, labels map[string]string) string {
		t.Helper()
		_, k, err := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: commit, Env: env, Labels: labels}, ImageInputs{})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	a := key(map[string]string{"X": "1", "Y": "2"}, nil)
	if b := key(map[string]string{"Y": "2", "X": "1"}, map[string]string{"requester": "bob"}); a != b {
		t.Errorf("same env (any order, other labels) must give the same key: %q %q", a, b)
	}
	for _, env := range []map[string]string{
		{"X": "1"},
		{"X": "1", "Y": "3"},
		{"X": "1Y2"},
		{"X": "1\nY=2"},
		{"X=1": "", "Y": "2"},
		{"": "X1Y2"},
	} {
		if k := key(env, nil); k == a {
			t.Errorf("env %q collides with %q", env, a)
		}
	}
	if key(map[string]string{"X": "1Y", "": "2"}, nil) == key(map[string]string{"X": "1", "Y": "2"}, nil) {
		t.Error("length-prefixed encoding must keep keys and values apart")
	}
}
