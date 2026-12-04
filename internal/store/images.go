package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// GitObject is an object of the job's commit: its type ("tree", "blob") and hash.
type GitObject struct{ Type, Hash string }

// ImageInputs is what Resolve needs to key the image builds of a submission. The server fills it
// before the store's transaction, from its git mirror and its downloads dir.
type ImageInputs struct {
	// Objects holds the object of every path the project's builds name, at the submitted commit
	// (context directories and Dockerfiles; "." is the root tree). A path the commit lacks has no
	// entry.
	Objects map[string]GitObject
	// Bases identifies the base image per platform: the sha256 of the release's
	// pitlane-base-<platform>.tar the server serves, or "version:<server version>" without one.
	// A new release changes it, so upgrading Pitlane rebuilds project images on the new base.
	Bases map[string]string
}

// imageKeyFormat versions the key: change it when what goes into a key changes.
const imageKeyFormat = "pitlane-image-v1"

// ImageKey is the key of a build on one platform: 32 hex digits of a sha256 over the project, the
// Dockerfile's path relative to the context, the context's git tree, the Dockerfile's blob when
// it lies outside the context (inside, the tree covers it), the sorted args, the platform and
// its base image. A change anywhere else in the repository leaves it alone.
func ImageKey(b api.ImageBuild, tree, dockerfileBlob, platform, base string) string {
	h := sha256.New()
	field := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) } // length-prefixed: no two inputs encode alike
	field(imageKeyFormat)
	field(b.Project)
	field(dockerfileInContext(b))
	field(tree)
	field(dockerfileBlob)
	for _, k := range slices.Sorted(maps.Keys(b.Args)) {
		field(k)
		field(b.Args[k])
	}
	field(platform)
	field(base)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// dockerfileInContext is the Dockerfile's path relative to the context, or "" when it lies
// outside it.
func dockerfileInContext(b api.ImageBuild) string {
	if b.Context == "." {
		return b.Dockerfile
	}
	rel, ok := strings.CutPrefix(b.Dockerfile, b.Context+"/")
	if !ok {
		return ""
	}
	return rel
}

// DockerfileInContext reports the Dockerfile's path relative to the build context, and whether it
// lies inside it at all (else the machine adds it to the context under a reserved name).
func DockerfileInContext(b api.ImageBuild) (string, bool) {
	rel := dockerfileInContext(b)
	return rel, rel != ""
}

var buildArgRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// repoPath reports whether p is a clean path inside the repository: relative, without "..",
// "." for the root.
func repoPath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, `\`) && path.Clean(p) == p &&
		p != ".." && !strings.HasPrefix(p, "../")
}

// normalizeBuild fills a build spec's defaults: context "." when empty, Dockerfile
// <context>/Dockerfile.
func normalizeBuild(b api.ImageBuildSpec) api.ImageBuildSpec {
	if b.Context == "" {
		b.Context = "."
	}
	if b.Dockerfile == "" {
		b.Dockerfile = path.Join(b.Context, "Dockerfile")
	}
	return b
}

// checkBuild validates a build spec (what says where problems are reported).
func checkBuild(bad func(string, ...any), what string, b *api.ImageBuildSpec) {
	n := normalizeBuild(*b)
	if !repoPath(n.Context) {
		bad("%s: build.context %q must be a clean relative path inside the repository (no .., not absolute)", what, b.Context)
	}
	if !repoPath(n.Dockerfile) || n.Dockerfile == "." {
		bad("%s: build.dockerfile %q must be a clean relative file path inside the repository (no .., not absolute)", what, b.Dockerfile)
	}
	for _, k := range slices.Sorted(maps.Keys(b.Args)) {
		if !buildArgRE.MatchString(k) {
			bad("%s: build.args name %q must be a valid ARG name", what, k)
		}
		if k == api.BuildArgBase {
			bad("%s: build.args may not set %s (every build gets the machine's base image there)", what, k)
		}
	}
}

// BuildPaths are the repository paths a project's builds name (contexts and Dockerfiles), for the
// server to look up at the submitted commit.
func BuildPaths(s api.ProjectSpec) []string {
	set := map[string]bool{}
	add := func(b *api.ImageBuildSpec) {
		if b != nil {
			n := normalizeBuild(*b)
			set[n.Context], set[n.Dockerfile] = true, true
		}
	}
	add(s.Build)
	for _, sc := range s.Scopes {
		add(sc.Build)
		for _, svc := range sc.Services {
			add(svc.Build)
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// freezeBuild resolves a build spec against the commit's objects into the per-platform keys.
func freezeBuild(project string, spec api.ImageBuildSpec, in ImageInputs, commit string) (*api.ImageBuild, error) {
	n := normalizeBuild(spec)
	b := &api.ImageBuild{Project: project, Context: n.Context, Dockerfile: n.Dockerfile, Args: maps.Clone(n.Args), Keys: map[string]string{}}
	ctx, ok := in.Objects[b.Context]
	if !ok || ctx.Type != "tree" {
		return nil, api.E(api.CodeInvalidSpec, "fix build.context in the project, or submit a commit that has it",
			"build.context %q is not a directory at commit %.12s", b.Context, commit)
	}
	df, ok := in.Objects[b.Dockerfile]
	if !ok || df.Type != "blob" {
		return nil, api.E(api.CodeInvalidSpec, "fix build.dockerfile in the project, or submit a commit that has it",
			"build.dockerfile %q is not a file at commit %.12s", b.Dockerfile, commit)
	}
	blob := ""
	if _, inside := DockerfileInContext(*b); !inside {
		blob = df.Hash
	}
	for _, p := range api.ImagePlatforms {
		b.Keys[p] = ImageKey(*b, ctx.Hash, blob, p, in.Bases[p])
	}
	return b, nil
}

// ImageBuilds lists every build a job spec carries: the job's and its services'.
func ImageBuilds(s api.JobSpec) []*api.ImageBuild {
	var out []*api.ImageBuild
	if s.ImageBuild != nil {
		out = append(out, s.ImageBuild)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Services)) {
		if b := s.Services[name].ImageBuild; b != nil {
			out = append(out, b)
		}
	}
	return out
}

// BuildTimeout is the build_timeout setting.
func BuildTimeout(s api.Settings) time.Duration { return duration(valid(s).BuildTimeout) }

// ImageMax is the image_max setting in bytes.
func ImageMax(s api.Settings) int64 {
	n, _ := api.ParseSize(valid(s).ImageMax)
	return n
}

// ImageRetention is the image_retention setting (0 keeps every image) and image_keep.
func ImageRetention(s api.Settings) (time.Duration, int) {
	n := valid(s)
	return duration(n.ImageRetention), n.ImageKeep
}
