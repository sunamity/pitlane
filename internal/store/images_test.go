package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

func buildSpec() api.ProjectSpec {
	s := validSpec()
	s.Image = ""
	s.Build = &api.ImageBuildSpec{Context: "ci", Args: map[string]string{"GO": "1.27", "A": "x"}}
	return s
}

func buildInputs() ImageInputs {
	return ImageInputs{
		Objects: map[string]GitObject{
			".":             {"tree", "root1"},
			"ci":            {"tree", "ci1"},
			"ci/Dockerfile": {"blob", "df1"},
			"Dockerfile":    {"blob", "rootdf1"},
			"docker/x.df":   {"blob", "xdf1"},
		},
		Bases: map[string]string{"linux/amd64": "base-amd64-1", "linux/arm64": "base-arm64-1"},
	}
}

func TestValidateBuildSpec(t *testing.T) {
	if err := ValidateSpec(buildSpec()); err != nil {
		t.Fatalf("valid build spec rejected: %v", err)
	}
	for name, tc := range map[string]struct {
		mod  func(*api.ProjectSpec)
		want string
	}{
		"image and build": {func(s *api.ProjectSpec) { s.Image = "x:1" }, "image or build, not both"},
		"absolute":        {func(s *api.ProjectSpec) { s.Build.Context = "/etc" }, "build.context"},
		"dotdot":          {func(s *api.ProjectSpec) { s.Build.Context = "../other" }, "build.context"},
		"unclean":         {func(s *api.ProjectSpec) { s.Build.Context = "a/../../b" }, "build.context"},
		"dockerfile dotdot": {func(s *api.ProjectSpec) { s.Build.Dockerfile = "ci/../../Dockerfile" },
			"build.dockerfile"},
		"arg name": {func(s *api.ProjectSpec) { s.Build.Args = map[string]string{"1x": "y"} }, "build.args name"},
		"arg base": {func(s *api.ProjectSpec) { s.Build.Args = map[string]string{"PITLANE_BASE": "y"} }, "may not set PITLANE_BASE"},
		"neither":  {func(s *api.ProjectSpec) { s.Build = nil }, "scope run: needs an image or a build"},
		"scope both": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Image, sc.Build = "x", &api.ImageBuildSpec{}
			s.Scopes["unit"] = sc
		}, "scope unit: give image or build"},
		"svc both": {func(s *api.ProjectSpec) {
			sc := s.Scopes["unit"]
			sc.Services = map[string]api.Service{"db": {Image: "x", Build: &api.ImageBuildSpec{}}}
			s.Scopes["unit"] = sc
		}, "service db: give image or build"},
	} {
		s := buildSpec()
		tc.mod(&s)
		if err := ValidateSpec(s); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	// A scope may build while the project pulls, and the other way round.
	s := validSpec()
	sc := s.Scopes["unit"]
	sc.Build = &api.ImageBuildSpec{Context: "."}
	s.Scopes["unit"] = sc
	if err := ValidateSpec(s); err != nil {
		t.Errorf("scope build under a project image: %v", err)
	}
	s.Image = ""
	if err := ValidateSpec(s); err == nil || !strings.Contains(err.Error(), "scope run: needs an image or a build") {
		t.Errorf("scope without image under a project without one: %v", err)
	}
}

func TestResolveBuild(t *testing.T) {
	p := api.Project{Name: "example", Version: 3, Spec: buildSpec()}
	commit := strings.Repeat("a", 40)
	spec, _, err := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: commit}, buildInputs())
	if err != nil {
		t.Fatal(err)
	}
	b := spec.ImageBuild
	if b == nil || b.Context != "ci" || b.Dockerfile != "ci/Dockerfile" || b.Project != "example" || spec.Image != "pitlane.local/default/example" || b.Org != "default" {
		t.Fatalf("frozen build: %+v image %q", b, spec.Image)
	}
	amd, arm := b.Keys["linux/amd64"], b.Keys["linux/arm64"]
	if !api.ValidImageKey(amd) || !api.ValidImageKey(arm) || amd == arm {
		t.Fatalf("keys per platform: %v", b.Keys)
	}
	if got := b.Tag("linux/amd64"); got != "pitlane.local/default/example:"+amd {
		t.Errorf("tag %q", got)
	}
	keyWith := func(mod func(*api.ProjectSpec, *ImageInputs)) string {
		t.Helper()
		s, in := buildSpec(), buildInputs()
		mod(&s, &in)
		spec, _, err := Resolve(api.Project{Name: "example", Spec: s}, api.SubmitRequest{Scope: "unit", Commit: commit}, in)
		if err != nil {
			t.Fatal(err)
		}
		return spec.ImageBuild.Keys["linux/amd64"]
	}
	same := map[string]func(*api.ProjectSpec, *ImageInputs){
		"unrelated repo change":   func(_ *api.ProjectSpec, in *ImageInputs) { in.Objects["."] = GitObject{"tree", "root2"} },
		"arg order":               func(s *api.ProjectSpec, _ *ImageInputs) { s.Build.Args = map[string]string{"A": "x", "GO": "1.27"} },
		"explicit default df":     func(s *api.ProjectSpec, _ *ImageInputs) { s.Build.Dockerfile = "ci/Dockerfile" },
		"dockerfile blob, inside": func(_ *api.ProjectSpec, in *ImageInputs) { in.Objects["ci/Dockerfile"] = GitObject{"blob", "df2"} }, // the tree covers it
		"other platform's base":   func(_ *api.ProjectSpec, in *ImageInputs) { in.Bases["linux/arm64"] = "base-arm64-2" },
	}
	for name, mod := range same {
		if k := keyWith(mod); k != amd {
			t.Errorf("%s changed the key", name)
		}
	}
	differ := map[string]func(*api.ProjectSpec, *ImageInputs){
		"context tree": func(_ *api.ProjectSpec, in *ImageInputs) { in.Objects["ci"] = GitObject{"tree", "ci2"} },
		"args":         func(s *api.ProjectSpec, _ *ImageInputs) { s.Build.Args["GO"] = "1.28" },
		"arg added":    func(s *api.ProjectSpec, _ *ImageInputs) { s.Build.Args["B"] = "" },
		"dockerfile path": func(s *api.ProjectSpec, in *ImageInputs) {
			s.Build.Dockerfile = "ci/Other.df"
			in.Objects["ci/Other.df"] = GitObject{"blob", "df1"}
		},
		"base": func(_ *api.ProjectSpec, in *ImageInputs) { in.Bases["linux/amd64"] = "base-amd64-2" },
	}
	seen := map[string]string{amd: "original"}
	for name, mod := range differ {
		k := keyWith(mod)
		if prev, dup := seen[k]; dup {
			t.Errorf("%s: same key as %s", name, prev)
		}
		seen[k] = name
	}
	// A Dockerfile outside the context: its blob is part of the key.
	outside := func(blob string) string {
		return keyWith(func(s *api.ProjectSpec, in *ImageInputs) {
			s.Build.Dockerfile = "docker/x.df"
			in.Objects["docker/x.df"] = GitObject{"blob", blob}
		})
	}
	if outside("xdf1") == outside("xdf2") {
		t.Error("a Dockerfile outside the context does not change the key")
	}
	// Stable: the same inputs give the same key, release after release of this code.
	if k := ImageKey(api.ImageBuild{Org: "o", Project: "p", Context: ".", Dockerfile: "Dockerfile"}, "t", "", "linux/amd64", "b"); k != stableKey {
		t.Errorf("ImageKey changed: %s (bump imageKeyFormat if that is intended, then update stableKey)", k)
	}

	// Missing paths at the commit fail the submit with a clear message.
	in := buildInputs()
	delete(in.Objects, "ci")
	if _, _, err := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: commit}, in); !api.IsCode(err, api.CodeInvalidSpec) || !strings.Contains(err.Error(), `build.context "ci" is not a directory`) {
		t.Errorf("missing context: %v", err)
	}
	in = buildInputs()
	in.Objects["ci/Dockerfile"] = GitObject{"tree", "x"}
	if _, _, err := Resolve(p, api.SubmitRequest{Scope: "unit", Commit: commit}, in); err == nil || !strings.Contains(err.Error(), "is not a file") {
		t.Errorf("Dockerfile that is a directory: %v", err)
	}

	// A scope's image replaces the project's build; services build too.
	s := buildSpec()
	sc := s.Scopes["run"]
	sc.Image = "alpine:3.20"
	sc.Services = map[string]api.Service{"api": {Build: &api.ImageBuildSpec{Context: "."}}}
	s.Scopes["run"] = sc
	spec, _, err = Resolve(api.Project{Name: "example", Spec: s}, api.SubmitRequest{Scope: "run", Commit: commit, Command: "x"}, buildInputs())
	if err != nil {
		t.Fatal(err)
	}
	svc := spec.Services["api"]
	if spec.ImageBuild != nil || spec.Image != "alpine:3.20" || svc.ImageBuild == nil || svc.Build != nil || svc.ImageBuild.Dockerfile != "Dockerfile" || len(spec.Builds()) != 1 {
		t.Errorf("scope image + service build: %+v / %+v", spec, svc)
	}
}

const stableKey = "75b36cd8312439ced3e8141a5cc62fb6"

func TestBuildPaths(t *testing.T) {
	s := buildSpec()
	sc := s.Scopes["run"]
	sc.Build = &api.ImageBuildSpec{Context: "web", Dockerfile: "docker/web.df"}
	s.Scopes["run"] = sc
	got := strings.Join(BuildPaths(s), ",")
	if got != "ci,ci/Dockerfile,docker/web.df,web" {
		t.Errorf("BuildPaths = %s", got)
	}
}

// Every example project parses and validates, the one that builds its image included.
func TestExampleProjects(t *testing.T) {
	files, _ := filepath.Glob("../../examples/projects/*.yaml")
	if len(files) < 4 {
		t.Fatalf("examples: %v", files)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		spec, _, err := ParseSpec(b)
		if err == nil {
			err = ValidateSpec(spec)
		}
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// Names Pitlane makes itself cannot be pulled as a project's image.
func TestReservedImages(t *testing.T) {
	for _, ref := range []string{"pitlane.local/default/app:abc", "pitlane-base", "pitlane-base:v1.2.3", "docker.io/library/pitlane-base:latest",
		"pitlane-base@sha256:" + strings.Repeat("a", 64), "PITLANE.LOCAL/x/y:z"} {
		s := validSpec()
		s.Image = ref
		if err := ValidateSpec(s); err == nil || !strings.Contains(err.Error(), "Pitlane reserves") {
			t.Errorf("%s: %v", ref, err)
		}
	}
	for _, ref := range []string{"pitlane-base-extra:1", "registry.example.com/pitlane-base:1", "alpine:3.20", "node:22"} {
		s := validSpec()
		s.Image = ref
		if err := ValidateSpec(s); err != nil {
			t.Errorf("%s refused: %v", ref, err)
		}
	}
	// Services too.
	s := validSpec()
	sc := s.Scopes["unit"]
	sc.Services = map[string]api.Service{"db": {Image: "pitlane-base:dev"}}
	s.Scopes["unit"] = sc
	if err := ValidateSpec(s); err == nil || !strings.Contains(err.Error(), "service db: image") {
		t.Errorf("service image: %v", err)
	}
}
