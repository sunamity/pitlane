package store

import (
	"encoding/json"
	"maps"
	"slices"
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
	warm := validSpec()
	name := slices.Sorted(maps.Keys(warm.Scopes))[0]
	warm.Warm = &api.WarmSpec{Scope: name}
	if err := ValidateSpec(warm); err != nil {
		t.Errorf("warm block on a scope rejected: %v", err)
	}
	warm.Warm = &api.WarmSpec{Scope: "nope"}
	if err := ValidateSpec(warm); err == nil || !strings.Contains(err.Error(), `warm.scope "nope"`) {
		t.Errorf("warm block on a missing scope: %v", err)
	}
	sharded := validSpec()
	sc := sharded.Scopes[name]
	sc.Shards = 3
	sharded.Scopes[name], sharded.Warm = sc, &api.WarmSpec{Scope: name}
	if err := ValidateSpec(sharded); err == nil || !strings.Contains(err.Error(), "has shards") {
		t.Errorf("warm block on a sharded scope: %v", err)
	}
	pin := validSpec()
	sc = pin.Scopes[name]
	sc.Requires = []string{"linux", api.PinLabel("vm-1")}
	pin.Scopes[name] = sc
	if err := ValidateSpec(pin); err == nil || !strings.Contains(err.Error(), "are the server's") {
		t.Errorf("a scope requiring a pin label: %v", err)
	}
	noScopes := validSpec()
	noScopes.Scopes = nil
	if err := ValidateSpec(noScopes); err == nil || !strings.Contains(err.Error(), "at least one scope") {
		t.Errorf("no scopes: %v", err)
	}
}

func TestValidateReadyAndCaches(t *testing.T) {
	ok := validSpec()
	ok.Caches = map[string]api.Cache{"runtime-cache": {Path: "/root/.runtime/cache"}, "build": {Path: "/root/.cache/build"}, "venv": {Path: "/opt/venv"}}
	ok.Scopes["db"] = api.ScopeSpec{Command: "make db-test", Cost: api.Cost{CPUs: 1, Memory: "1GiB"},
		Caches: map[string]api.Cache{"fixtures": {Path: "/root/.cache/fixtures"}},
		Services: map[string]api.Service{
			"redis": {Image: "redis:7", Ready: &api.Ready{TCP: 6379}},
			"web":   {Image: "web:1", Ready: &api.Ready{HTTP: "http://localhost:80/health", Timeout: "2m", Interval: "500ms"}},
			"db": {Image: "db:1", Ready: &api.Ready{Command: []string{"pg_isready", "-U", "postgres"}},
				Caches: map[string]api.Cache{"db-data": {Path: "/var/lib/db/data", PerJob: true}}},
		}}
	if err := ValidateSpec(ok); err != nil {
		t.Fatalf("valid ready/caches rejected: %v", err)
	}

	for name, tc := range map[string]struct {
		mod  func(*api.ProjectSpec)
		want string
	}{
		"no kind":       {func(s *api.ProjectSpec) { setReady(s, api.Ready{Timeout: "10s"}) }, "exactly one of tcp, http or command"},
		"two kinds":     {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: 1, HTTP: "http://x/"}) }, "exactly one of tcp, http or command"},
		"port low":      {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: -1}) }, "ready.tcp -1 must be a port"},
		"port high":     {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: 70000}) }, "ready.tcp 70000 must be a port"},
		"http scheme":   {func(s *api.ProjectSpec) { setReady(s, api.Ready{HTTP: "ftp://localhost/"}) }, "ready.http"},
		"http no host":  {func(s *api.ProjectSpec) { setReady(s, api.Ready{HTTP: "/health"}) }, "ready.http"},
		"empty program": {func(s *api.ProjectSpec) { setReady(s, api.Ready{Command: []string{" "}}) }, "ready.command must start"},
		"timeout":       {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: 1, Timeout: "soon"}) }, "ready.timeout"},
		"interval":      {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: 1, Interval: "-1s"}) }, "ready.interval"},
		"interval fast": {func(s *api.ProjectSpec) { setReady(s, api.Ready{TCP: 1, Interval: "50ms"}) }, "ready.interval \"50ms\" must be at least 100ms"},
		"cache rel":     {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "root/.cache"}} }, "cache c: path"},
		"cache root":    {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/"}} }, "cache c: path"},
		"cache name":    {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"Bad Name": {Path: "/x"}} }, "cache name"},
		"cache unclean": {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/root/../etc"}} }, "cache c: path"},
		"cache slash":   {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/root/.cache/"}} }, "cache c: path"},
		"cache proc":    {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/proc/x"}} }, "is under /proc"},
		"cache dev":     {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/dev"}} }, "is under /dev"},
		"cache ws":      {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/workspace"}} }, "/workspace"},
		"cache out":     {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/pitlane/out"}} }, "is under /pitlane"},
		"cache dup": {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"a": {Path: "/c"}, "b": {Path: "/c"}} },
			`scope unit: job container: caches a and b have the same path "/c"`},
		"merged dup": {func(s *api.ProjectSpec) {
			s.Caches = map[string]api.Cache{"a": {Path: "/c"}}
			sc := s.Scopes["unit"]
			sc.Caches = map[string]api.Cache{"b": {Path: "/c"}}
			s.Scopes["unit"] = sc
		}, `scope unit: job container: caches a and b have the same path "/c"`},
		"service dup": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Services = map[string]api.Service{"svc": {Image: "x:1", Caches: map[string]api.Cache{"a": {Path: "/d"}, "b": {Path: "/d"}}}}
			s.Scopes["unit"] = sc
		}, `scope unit: service svc: caches a and b have the same path "/d"`},
		"per_job mixed": {func(s *api.ProjectSpec) {
			s.Caches = map[string]api.Cache{"data": {Path: "/data"}}
			sc := s.Scopes["unit"]
			sc.Services = map[string]api.Service{"svc": {Image: "x:1", Caches: map[string]api.Cache{"data": {Path: "/d", PerJob: true}}}}
			s.Scopes["unit"] = sc
		}, "cache data is per_job in one place and shared in another"},
		"sync per_job": {func(s *api.ProjectSpec) {
			s.Caches = map[string]api.Cache{"c": {Path: "/c", PerJob: true, Sync: "shared"}}
		}, "cache c: a per_job cache cannot sync"},
		"sync dots": {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/c", Sync: "../x"}} }, `cache c: sync "../x"`},
		"sync abs":  {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/c", Sync: "/x"}} }, `cache c: sync "/x"`},
		"sync deep": {func(s *api.ProjectSpec) { s.Caches = map[string]api.Cache{"c": {Path: "/c", Sync: "a/b/c/d"}} }, `cache c: sync "a/b/c/d"`},
		"sync service": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Services = map[string]api.Service{"svc": {Image: "x:1", Caches: map[string]api.Cache{"d": {Path: "/d", Sync: "s"}}}}
			s.Scopes["unit"] = sc
		}, "scope unit: service svc: cache d: sync belongs on the project's or the scope's cache"},
		"ready past job timeout": {func(s *api.ProjectSpec) {
			s.Timeout = "10m"
			setReady(s, api.Ready{TCP: 1, Timeout: "11m"})
		}, "ready.timeout 11m is longer than the job's timeout 10m0s"},
		"scope cache": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Caches = map[string]api.Cache{"c": {Path: "rel"}}
			s.Scopes["unit"] = sc
		}, "scope unit: cache c: path"},
		"service cache": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Services = map[string]api.Service{"svc": {Image: "x:1", Caches: map[string]api.Cache{"d": {Path: "data"}}}}
			s.Scopes["unit"] = sc
		}, "scope unit: service svc: cache d: path"},
	} {
		s := validSpec()
		tc.mod(&s)
		err := ValidateSpec(s)
		if !api.IsCode(err, api.CodeInvalidSpec) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
}

// A cache inside the checkout (node_modules, .turbo) is allowed; only /workspace itself is not.
func TestCacheInsideWorkspace(t *testing.T) {
	s := validSpec()
	s.Caches = map[string]api.Cache{"deps": {Path: "/workspace/node_modules"}}
	if err := ValidateSpec(s); err != nil {
		t.Fatalf("a cache under /workspace: %v", err)
	}
}

// setReady gives the unit scope one service with the readiness check r.
func setReady(s *api.ProjectSpec, r api.Ready) {
	sc := s.Scopes["unit"]
	sc.Services = map[string]api.Service{"svc": {Image: "x:1", Ready: &r}}
	s.Scopes["unit"] = sc
}

func TestResolveFreezesReadyAndCaches(t *testing.T) {
	p := api.Project{Name: "example", Spec: validSpec()}
	p.Spec.Caches = map[string]api.Cache{"runtime-cache": {Path: "/root/.runtime/cache"}, "deps": {Path: "/root/.deps"}}
	sc := p.Spec.Scopes["unit"]
	sc.Caches = map[string]api.Cache{"deps": {Path: "/opt/deps"}, "extra": {Path: "/opt/extra"}}
	sc.Services = map[string]api.Service{
		"redis": {Image: "redis:7", Ready: &api.Ready{TCP: 6379}},
		"db":    {Image: "db:1", Ready: &api.Ready{Command: []string{"check"}, Timeout: "5s"}, Caches: map[string]api.Cache{"db-data": {Path: "/data"}}},
		"plain": {Image: "plain:1"},
	}
	p.Spec.Scopes["unit"] = sc
	spec, _, err := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: strings.Repeat("a", 40)}, ImageInputs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Caches) != 3 || spec.Caches["deps"].Path != "/opt/deps" || spec.Caches["runtime-cache"].Path != "/root/.runtime/cache" || spec.Caches["extra"].Path != "/opt/extra" {
		t.Errorf("caches merge: %v", spec.Caches)
	}
	if r := spec.Services["redis"].Ready; r == nil || r.TCP != 6379 || r.Timeout != "60s" || r.Interval != "1s" {
		t.Errorf("redis ready not frozen with defaults: %+v", r)
	}
	if r := spec.Services["db"].Ready; r == nil || r.Timeout != "5s" || r.Interval != "1s" || spec.Services["db"].Caches["db-data"].Path != "/data" {
		t.Errorf("db: %+v", spec.Services["db"])
	}
	if spec.Services["plain"].Ready != nil {
		t.Errorf("a service without ready got one: %+v", spec.Services["plain"].Ready)
	}
	// Freezing never writes into the stored project.
	spec.Services["db"].Ready.Command[0] = "changed"
	spec.Services["db"].Caches["db-data"] = api.Cache{Path: "/changed"}
	spec.Caches["deps"] = api.Cache{Path: "/changed"}
	if got := p.Spec.Scopes["unit"].Services["db"]; got.Ready.Timeout != "5s" || got.Ready.Interval != "" ||
		got.Ready.Command[0] != "check" || got.Caches["db-data"].Path != "/data" {
		t.Errorf("project spec mutated: %+v", got)
	}
	if p.Spec.Caches["deps"].Path != "/root/.deps" || p.Spec.Scopes["unit"].Caches["deps"].Path != "/opt/deps" {
		t.Errorf("project caches mutated: %v %v", p.Spec.Caches, p.Spec.Scopes["unit"].Caches)
	}
	// A ready.timeout past the job's (stored before that was refused) is frozen at the job's.
	long := api.Project{Name: "example", Spec: validSpec()}
	long.Spec.Timeout = "5m"
	setReady(&long.Spec, api.Ready{TCP: 1, Timeout: "1h"})
	if spec, _, err := Resolve(long, api.SubmitRequest{Scope: "unit", Commit: strings.Repeat("a", 40)}, ImageInputs{}); err != nil ||
		spec.Services["svc"].Ready.Timeout != "5m0s" {
		t.Errorf("ready.timeout not clamped to the job's: %+v %v", spec.Services["svc"].Ready, err)
	}
	// A merge that a stored project never had validated is refused at submit.
	dup := api.Project{Name: "example", Spec: validSpec()}
	dup.Spec.Caches = map[string]api.Cache{"a": {Path: "/c"}}
	dsc := dup.Spec.Scopes["unit"]
	dsc.Caches = map[string]api.Cache{"b": {Path: "/c"}}
	dup.Spec.Scopes["unit"] = dsc
	if _, _, err := Resolve(dup, api.SubmitRequest{Scope: "unit", Commit: strings.Repeat("a", 40)}, ImageInputs{}); !api.IsCode(err, api.CodeInvalidSpec) {
		t.Errorf("duplicate cache paths after the merge: %v", err)
	}
	// A spec without the new fields renders as before (change detection depends on it).
	if y := RenderYAML(validSpec()); strings.Contains(y, "ready") || strings.Contains(y, "caches") {
		t.Errorf("empty fields rendered:\n%s", y)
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
	if s.StarveAfter != "10m" || s.CPUOvercommit != 1.25 || s.PackWindow != 8 || s.ProfileWindow != DefaultProfileWindow || s.Backfill != "on" || s.JoinRequests != "on" {
		t.Errorf("scheduling defaults: %+v", s)
	}
	for _, bad := range []api.Settings{{StarveAfter: "-1m"}, {LeaseTTL: "0"}, {Retention: "10m"}, {ProfileWindow: -2},
		{CPUOvercommit: 0.5}, {PackWindow: 101}, {MemoryHeadroom: 11}, {Backfill: "maybe"}, {JoinRequests: "yes"}, {MaxAttempts: -1}} {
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

// A cache is a path, or {path, per_job}; a shared one is written as its path, in JSON and YAML.
func TestCacheForms(t *testing.T) {
	spec, _, err := ParseSpec([]byte(`project: p
image: x
caches: {deps: /root/.deps}
scopes:
  unit:
    command: make
    cost: {cpus: 1, memory: 1GiB}
    services:
      db:
        image: db
        caches:
          data: {path: /var/lib/db, per_job: true}
          shared: {path: /opt/shared}
`))
	if err != nil {
		t.Fatal(err)
	}
	db := spec.Scopes["unit"].Services["db"]
	if spec.Caches["deps"] != (api.Cache{Path: "/root/.deps"}) || db.Caches["data"] != (api.Cache{Path: "/var/lib/db", PerJob: true}) ||
		db.Caches["shared"] != (api.Cache{Path: "/opt/shared"}) {
		t.Fatalf("parsed: %+v %+v", spec.Caches, db.Caches)
	}
	b, err := json.Marshal(db.Caches)
	if err != nil || string(b) != `{"data":{"path":"/var/lib/db","per_job":true},"shared":"/opt/shared"}` {
		t.Errorf("json: %s %v", b, err)
	}
	var back map[string]api.Cache
	if err := json.Unmarshal(b, &back); err != nil || back["data"] != db.Caches["data"] || back["shared"] != db.Caches["shared"] {
		t.Errorf("json round trip: %+v %v", back, err)
	}
	if y := RenderYAML(spec); !strings.Contains(y, "deps: /root/.deps") || !strings.Contains(y, "per_job: true") ||
		!strings.Contains(y, "shared: /opt/shared") {
		t.Errorf("yaml:\n%s", y)
	}
	// A synced cache is the object form, with the subdirectory that syncs.
	sy, _, err := ParseSpec([]byte("project: p\nimage: x\ncaches:\n  turbo: {path: /cache/turbo, sync: shared}\nscopes: {}\n"))
	if err != nil || sy.Caches["turbo"] != (api.Cache{Path: "/cache/turbo", Sync: "shared"}) {
		t.Fatalf("synced cache: %+v %v", sy.Caches, err)
	}
	if b, err := json.Marshal(sy.Caches); err != nil || string(b) != `{"turbo":{"path":"/cache/turbo","sync":"shared"}}` {
		t.Errorf("synced json: %s %v", b, err)
	}
	if y := RenderYAML(sy); !strings.Contains(y, "sync: shared") {
		t.Errorf("synced yaml:\n%s", y)
	}
	for _, bad := range []string{`{path: /x, perjob: true}`, `[/x]`} {
		if _, _, err := ParseSpec([]byte("project: p\nimage: x\ncaches:\n  c: " + bad + "\nscopes: {}\n")); err == nil {
			t.Errorf("cache %s accepted", bad)
		}
	}
	if err := json.Unmarshal([]byte(`{"path":"/x","perjob":true}`), new(api.Cache)); err == nil {
		t.Error("json cache with an unknown field accepted")
	}
}

// Agent sessions sharing one token are fair-shared per session; a requester label wins.
func TestFairKeySession(t *testing.T) {
	if a, b := FairKey(map[string]string{"session": "s1"}, "agents"), FairKey(map[string]string{"session": "s2"}, "agents"); a == b {
		t.Fatalf("one key for two sessions: %s", a)
	}
	if k := FairKey(map[string]string{"session": "s1", "requester": "ci"}, "agents"); k != "requester:ci" {
		t.Fatalf("requester wins: %s", k)
	}
	if k := FairKey(nil, "agents"); k != "token:agents" {
		t.Fatalf("token: %s", k)
	}
}

func TestSupersedeKey(t *testing.T) {
	req := api.SubmitRequest{Project: "p", Scope: "unit", Commit: "c1", SupersedeKey: "branch=x"}
	base := SupersedeKey("Alice", req)
	if base == "" || SupersedeKey("alice", req) != base {
		t.Fatalf("the submitter folds like SameSubmitter: %q", base)
	}
	other := req
	other.Commit = "c2"
	if SupersedeKey("alice", other) != base {
		t.Fatal("the commit is not part of the key")
	}
	for name, mut := range map[string]func(*api.SubmitRequest){
		"scope":   func(r *api.SubmitRequest) { r.Scope = "lint" },
		"command": func(r *api.SubmitRequest) { r.Command = "go test ./a" },
		"env":     func(r *api.SubmitRequest) { r.Env = map[string]string{"A": "1"} },
		"key":     func(r *api.SubmitRequest) { r.SupersedeKey = "branch=y" },
	} {
		r := req
		mut(&r)
		if SupersedeKey("alice", r) == base {
			t.Errorf("%s is part of the key", name)
		}
	}
	if SupersedeKey("bob", req) == base {
		t.Error("the submitter is part of the key")
	}
	h := req
	h.Handoff = true
	if SupersedeKey("alice", h) != "" || SupersedeKey("alice", api.SubmitRequest{Project: "p", Scope: "unit"}) != "" {
		t.Error("hand-offs and submissions without a key supersede nothing")
	}
}
