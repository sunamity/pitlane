package api

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ---- images built from the repository (architecture §4, Images) ----

// ImageBuildSpec builds an image from the job's commit instead of pulling one: the project, a
// scope or a service declares it in place of `image`. Paths are relative to the repository root
// and may not leave it.
type ImageBuildSpec struct {
	Context string `json:"context" yaml:"context"` // directory; "." is the repository root
	// Dockerfile is a path in the repository; default <context>/Dockerfile. It may lie outside
	// the context.
	Dockerfile string `json:"dockerfile,omitempty" yaml:"dockerfile,omitempty"`
	// Args are build args (ARG). They are part of the image key and visible to every caller that
	// can read the project, like the Dockerfile itself: never put secrets here.
	Args map[string]string `json:"args,omitempty" yaml:"args,omitempty"`
}

// ImageBuild is a build frozen into a job spec at submit. The image key differs per platform
// (each platform's base image is part of it), so the machine picks the key of its container
// runtime's platform; the image's tag is ImageTag(org, project, key), a local name that is
// never pulled from or pushed to a registry.
type ImageBuild struct {
	Org        string            `json:"org"`
	Project    string            `json:"project"`
	Context    string            `json:"context"`    // normalized: "." or a clean relative path
	Dockerfile string            `json:"dockerfile"` // path in the repository
	Args       map[string]string `json:"args,omitempty"`
	Keys       map[string]string `json:"keys"` // platform (linux/amd64) -> image key
	// Bases is the base image each key names, per platform: "sha256:<sum of the release's
	// pitlane-base tar>" or "version:<server version>" (store.ImageInputs.Bases). Jobs submitted
	// before it was recorded have none.
	Bases map[string]string `json:"bases,omitempty"`
}

// Tag is the image's local tag on platform ("" when the build has no key for it).
func (b ImageBuild) Tag(platform string) string {
	key := b.Keys[platform]
	if key == "" {
		return ""
	}
	return ImageTag(b.Org, b.Project, key)
}

// DockerfileInContext is the Dockerfile's path relative to the context, and whether it lies
// inside it at all (else the machine adds it to the context under a reserved name).
func (b ImageBuild) DockerfileInContext() (string, bool) {
	if b.Context == "." {
		return b.Dockerfile, true
	}
	rel, ok := strings.CutPrefix(b.Dockerfile, b.Context+"/")
	return rel, ok
}

// Builds lists every build a job spec carries: the job's, then its services' by name.
func (s JobSpec) Builds() []*ImageBuild {
	var out []*ImageBuild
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

// ImageRegistry is the registry part of every built image's tag. It is a name only: nothing is
// ever pulled from or pushed to it.
const ImageRegistry = "pitlane.local"

// ImagePlatforms are the platforms a build is keyed for: the container platforms of the
// machines (Linux containers, on Linux hosts or in macOS VMs).
var ImagePlatforms = []string{"linux/amd64", "linux/arm64"}

var notRepoChar = regexp.MustCompile(`[^a-z0-9]+`)

// ImageRepo is the repository of a project's built images: pitlane.local/<org>/<project>, the
// names reduced to what a Docker repository name allows. The key is unique across orgs and
// projects too (both are part of it).
func ImageRepo(org, project string) string {
	return ImageRegistry + "/" + repoName(org) + "/" + repoName(project)
}

func repoName(s string) string {
	name := strings.Trim(notRepoChar.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if name == "" {
		name = "x"
	}
	return name
}

// ImageTag is the local tag of a project's image with key.
func ImageTag(org, project, key string) string { return ImageRepo(org, project) + ":" + key }

// ReservedImage reports whether an image reference names what only Pitlane makes: its built
// images (pitlane.local/…) or its base image (pitlane-base, which machines load from their
// server). A project that pulled such a name would get whatever a registry or another project
// put there.
func ReservedImage(ref string) bool {
	r := strings.ToLower(strings.TrimSpace(ref))
	for _, p := range []string{"docker.io/library/", "docker.io/", "index.docker.io/library/", "index.docker.io/"} {
		r = strings.TrimPrefix(r, p)
	}
	if strings.HasPrefix(r, ImageRegistry+"/") {
		return true
	}
	repo, _, _ := strings.Cut(r, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return repo == BaseImageRepo
}

// PlatformSlug turns linux/amd64 into linux-amd64, the form in URLs and file names.
func PlatformSlug(platform string) string { return strings.ReplaceAll(platform, "/", "-") }

// PlatformOf turns a slug back into a platform ("" when it names none of ImagePlatforms).
func PlatformOf(slug string) string {
	for _, p := range ImagePlatforms {
		if PlatformSlug(p) == slug {
			return p
		}
	}
	return ""
}

var imageKeyRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidImageKey reports whether s has the form of an image key (32 hex digits).
func ValidImageKey(s string) bool { return imageKeyRE.MatchString(s) }

// Image states in images.list.
const (
	ImageBuilt    = "built"    // stored on the server
	ImageBuilding = "building" // a machine holds the build lease
	ImageMissing  = "missing"  // a job asked for it; nobody has built it yet (or it was deleted)
)

// Image is one image of a project on one platform, as the server knows it. A job's submit records
// the keys it needs (state missing); a machine builds and uploads it (built); machines that lack
// it load it from the server.
type Image struct {
	Project    string `json:"project"`
	Key        string `json:"key"`
	Platform   string `json:"platform"`
	Tag        string `json:"tag"`
	State      string `json:"state"`                 // built | building | missing
	BuildingOn string `json:"building_on,omitempty"` // the machine holding the build lease
	Size       int64  `json:"size,omitempty"`        // bytes of the stored docker-save tar
	SHA256     string `json:"sha256,omitempty"`      // of the stored tar
	// ImageIDs identify the stored image: its config digest (the image ID of Docker's image
	// store), then its OCI manifest digests (the ID with the containerd image store). A machine
	// uses a local copy of the tag only when its ID is one of them.
	ImageIDs []string `json:"image_ids,omitempty"`
	// File is the stored tar's name in the key's directory (server-internal).
	File      string     `json:"-"`
	BuiltBy   string     `json:"built_by,omitempty"`  // machine
	BuiltJob  string     `json:"built_job,omitempty"` // the job whose machine built it
	BuiltAt   *time.Time `json:"built_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"` // first asked for
	LastUsed  time.Time  `json:"last_used"`  // last submitted, built or loaded
}

// ImageLeaseRequest is what machine.image_lease takes: the base image the machine would build
// on. Only a machine whose base is the one the image key was computed for may build: the
// default helper image of its release (BaseRef "pitlane-base:<Version>"), with BaseID the ID
// of the release's base image tar the server serves (or, when the server serves none, the
// server's own version).
type ImageLeaseRequest struct {
	BaseRef string `json:"base_ref"` // the machine's helper_image
	BaseID  string `json:"base_id"`  // its image ID
	Version string `json:"version"`  // the agent's version
}

// ImageLease is a granted build lease (machine.image_lease): this machine builds the image and
// uploads it. It lasts as long as the job's own lease; another machine gets code image_building
// until the image is uploaded, the lease released, or the job ends or loses its lease.
type ImageLease struct {
	Tag            string `json:"tag"`
	BuildTimeoutMs int64  `json:"build_timeout_ms"` // the build_timeout setting
	MaxBytes       int64  `json:"max_bytes"`        // the image_max setting: the upload limit
}

// Where a job's image came from (Report.Image, Job.Image).
const (
	ImageSourceBuilt  = "built"  // this machine built it (and uploaded it)
	ImageSourceLoaded = "loaded" // loaded from the server
	ImageSourceLocal  = "local"  // already on the machine
)

// JobImage says where the image of a job built from the repository came from.
type JobImage struct {
	Tag     string `json:"tag"`
	Source  string `json:"source"`             // built | loaded | local
	BuiltBy string `json:"built_by,omitempty"` // the machine that built it, when known
	BuildMs int64  `json:"build_ms,omitempty"` // how long the build took (source built)
}

// Event types of images.
const (
	EvImageBuilt   = "image.built"   // a machine uploaded a built image
	EvImageLoaded  = "image.loaded"  // a machine downloaded an image to load it
	EvImageDeleted = "image.deleted" // images.delete or the image retention removed it
)

// The base image: the helper image the agent runs, and the image project Dockerfiles build FROM
// (ARG PITLANE_BASE / FROM ${PITLANE_BASE}). Releases carry it as a docker-save tar per
// platform, which the server serves under /dl/ and machines load; no registry is involved.
const (
	BaseImageRepo = "pitlane-base"
	// BuildArgBase is the build arg every build gets: the base image's local tag.
	BuildArgBase = "PITLANE_BASE"
)

// BaseImageFile is the release file of the base image for platform: pitlane-base-linux-amd64.tar.
func BaseImageFile(platform string) string {
	return BaseImageRepo + "-" + PlatformSlug(platform) + ".tar"
}
