package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/docker"
)

// DefaultHelperImage is the helper and base image of this agent: pitlane-base:<version>. It
// is loaded from the server, never pulled (BaseLoader).
func DefaultHelperImage() string { return api.BaseImageRepo + ":" + Version }

// helperDockerfile builds the helper image of a development build from the agent's own binary.
//
//go:embed helper.Dockerfile
var helperDockerfile []byte

// BaseLoader makes the base image present on a container runtime without a registry.
type BaseLoader struct {
	Docker *docker.Client
	Server string // the server's base URL; its /dl/ serves the release's base image tars
	Arch   string // the container runtime's architecture (Go name: amd64, arm64)
	// ReleaseKey verifies the release's SHA256SUMS.sig; default build.ReleaseSigningKey.
	ReleaseKey string
	TmpDir     string // where a downloaded tar waits for its checksum check
	HTTP       *http.Client
	Labels     map[string]string // labels on an image built for a development build
	Logf       func(format string, args ...any)
}

func (b BaseLoader) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
	}
}

// Ensure makes ref present and says how: "present", "loaded" (pitlane-base:<release> from the
// server's /dl/, after checking it against the release's signed SHA256SUMS), "built" (the
// pitlane-base of a development build, from this binary) or "pulled" (any other image, an
// explicit helper_image).
func (b BaseLoader) Ensure(ctx context.Context, ref string) (string, error) {
	if ok, err := b.Docker.ImageExists(ctx, ref); err != nil || ok {
		return "present", err
	}
	repo, tag := docker.SplitRef(ref)
	switch {
	case repo == api.BaseImageRepo && api.IsReleaseVersion(tag):
		return "loaded", b.load(ctx, ref)
	case repo == api.BaseImageRepo:
		return "built", b.buildDev(ctx, ref)
	}
	_, err := b.Docker.EnsureImage(ctx, ref, nil)
	return "pulled", err
}

// load downloads the release's base image tar for this runtime's platform from the server,
// verifies it, and loads it.
func (b BaseLoader) load(ctx context.Context, ref string) error {
	key := b.ReleaseKey
	if key == "" {
		key = build.ReleaseSigningKey
	}
	platform := "linux/" + b.Arch
	file := api.BaseImageFile(platform)
	sums, err := b.get(ctx, "SHA256SUMS")
	if err != nil {
		return err
	}
	sig, err := b.get(ctx, "SHA256SUMS.sig")
	if err != nil {
		return err
	}
	if err := build.VerifySSHSig(key, build.ReleaseNamespace, sums, sig); err != nil {
		return fmt.Errorf("the server's SHA256SUMS: %w; not loading %s", err, file)
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			want = strings.ToLower(f[0])
		}
	}
	if want == "" {
		return fmt.Errorf("the server's release has no %s (it predates base image downloads); upgrade the server's release files: pitlane release fetch", file)
	}
	resp, err := b.open(ctx, file)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(b.TmpDir, "pitlane-base-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	b.logf("downloading %s from %s (%s)", file, b.Server, api.FormatSize(resp.ContentLength))
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		return fmt.Errorf("download %s: %w", file, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s from the server does not match the release's SHA256SUMS (%s, want %s); not loading it", file, got, want)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	loaded, err := b.Docker.ImageLoad(ctx, tmp)
	if err != nil {
		return err
	}
	if ok, err := b.Docker.ImageExists(ctx, ref); err != nil || !ok {
		return fmt.Errorf("the server serves %s %v, not %s: the server and this machine run different releases; upgrade the older one (%v)", file, loaded, ref, err)
	}
	b.logf("loaded %s", ref)
	return nil
}

func (b BaseLoader) open(ctx context.Context, name string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(b.Server, "/")+"/dl/"+name, nil)
	if err != nil {
		return nil, err
	}
	hc := b.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s from the server: %w", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		return nil, fmt.Errorf("download %s from the server: %s: %s (on the server: pitlane release fetch)", name, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func (b BaseLoader) get(ctx context.Context, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := b.open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// buildDev builds the base image of a development build: helper.Dockerfile with this very
// binary, which must then be a linux binary of the runtime's architecture.
func (b BaseLoader) buildDev(ctx context.Context, ref string) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != b.Arch {
		return fmt.Errorf("%s is missing, and this development build (%s/%s) cannot build it for a linux/%s runtime: "+
			"build it in a Pitlane checkout (docker build -t %s .), or set helper_image in the agent config", ref, runtime.GOOS, runtime.GOARCH, b.Arch, ref)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	var ctxTar bytes.Buffer
	tw := tar.NewWriter(&ctxTar)
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{{"Dockerfile", 0o644, helperDockerfile}, {"pitlane", 0o755, bin}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		tw.Write(f.data)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	b.logf("building %s from this development build", ref)
	_, err = b.Docker.ImageBuild(ctx, &ctxTar, docker.BuildOptions{Tag: ref, Dockerfile: "Dockerfile", Labels: b.Labels,
		Platform: "linux/" + b.Arch}, nil)
	if err != nil {
		return fmt.Errorf("build %s: %w", ref, err)
	}
	return nil
}
