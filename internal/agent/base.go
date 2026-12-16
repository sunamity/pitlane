package agent

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"debug/elf"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// Executable is the binary a development build puts into its base image; default this one.
	Executable string
	Logf       func(format string, args ...any)
}

func (b BaseLoader) platform() string { return "linux/" + b.Arch }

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
	return b.get(ctx, ref, false)
}

// Check says how Ensure would get ref without getting it: "present", or for a missing image
// "not loaded yet; …" once the server's release (signature, checksum line, tar) is in place,
// "not built yet; …" for a development build, or "not pulled yet; …" when the registry
// serves it. An error says why Ensure would fail.
func (b BaseLoader) Check(ctx context.Context, ref string) (string, error) {
	return b.get(ctx, ref, true)
}

// get is Ensure, or with dryRun Check: the one place that decides where the base image
// comes from.
func (b BaseLoader) get(ctx context.Context, ref string, dryRun bool) (string, error) {
	if ok, err := b.Docker.ImageExists(ctx, ref); err != nil || ok {
		return "present", err
	}
	repo, tag := docker.SplitRef(ref)
	switch {
	case repo == api.BaseImageRepo && api.IsReleaseVersion(tag):
		if dryRun {
			path, _, err := b.release(ctx, tag)
			if err != nil {
				return "", err
			}
			resp, err := b.open(ctx, "HEAD", path)
			if err != nil {
				return "", err
			}
			resp.Body.Close()
			return "not loaded yet; the server serves " + path + " (the agent loads it for the first job)", nil
		}
		return "loaded", b.load(ctx, ref, tag)
	case repo == api.BaseImageRepo:
		if dryRun {
			return "not built yet; this development build builds it for the first job", nil
		}
		return "built", b.buildDev(ctx, ref)
	}
	if dryRun {
		if err := b.Docker.DistributionInspect(ctx, ref); err != nil {
			return "", err
		}
		return "not pulled yet; the registry serves it (the agent pulls it for the first job)", nil
	}
	_, err := b.Docker.EnsureImage(ctx, ref, nil)
	return "pulled", err
}

// release returns where the server serves this platform's base image tar of release version,
// and its checksum from that release's signed SHA256SUMS (releaseFile).
func (b BaseLoader) release(ctx context.Context, version string) (path, sum string, err error) {
	file := api.BaseImageFile(b.platform())
	path, sum, err = b.releaseFile(ctx, version, file)
	if err == nil && sum == "" {
		err = fmt.Errorf("the server's release has no %s (it predates base image downloads); upgrade the server's release files: pitlane release fetch", file)
	}
	return path, sum, err
}

// releaseFile reads the SHA256SUMS of release version from the server, checks its signature
// with the release key and returns where the server serves file of that release, and its
// checksum ("" when the release has no line for it). A server that keeps earlier releases serves
// each under /dl/<version>/, so a machine still on the previous release during a rollout gets
// its own base image; one from before that serves only its current release, under /dl/.
func (b BaseLoader) releaseFile(ctx context.Context, version, file string) (path, sum string, err error) {
	dir := version + "/"
	sums, err := b.read(ctx, dir+"SHA256SUMS")
	var de *downloadErr
	if errors.As(err, &de) && de.status == http.StatusNotFound && !de.api {
		dir = "" // a server from before kept releases: its current one is all it has
		sums, err = b.read(ctx, "SHA256SUMS")
	}
	if err != nil {
		return "", "", err
	}
	sum, err = b.verifiedSum(ctx, dir, file, sums)
	return dir + file, sum, err
}

// verifiedSum checks the signature of sums (dir's SHA256SUMS) with the release key and returns
// file's checksum ("" when the release has no line for it).
func (b BaseLoader) verifiedSum(ctx context.Context, dir, file string, sums []byte) (string, error) {
	key := b.ReleaseKey
	if key == "" {
		key = build.ReleaseSigningKey
	}
	sig, err := b.read(ctx, dir+"SHA256SUMS.sig")
	if err != nil {
		return "", err
	}
	verified, err := build.VerifiedSums(key, sums, sig)
	if err != nil {
		return "", fmt.Errorf("the server's SHA256SUMS: %w; not using %s", err, file)
	}
	return verified[file], nil
}

// load downloads the base image tar of release version for this runtime's platform from the
// server, verifies it, and loads it.
func (b BaseLoader) load(ctx context.Context, ref, version string) error {
	file, want, err := b.release(ctx, version)
	if err != nil {
		return err
	}
	resp, err := b.open(ctx, "GET", file)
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

func (b BaseLoader) open(ctx context.Context, method, name string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(b.Server, "/")+"/dl/"+name, nil)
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
		de := &downloadErr{name: name, status: resp.StatusCode, msg: resp.Status + ": " + strings.TrimSpace(string(body))}
		var e api.Error
		if json.Unmarshal(body, &e) == nil && e.Code != "" {
			de.api, de.msg = true, e.Message
			if e.Next != "" {
				de.msg += " (" + e.Next + ")"
			}
		}
		return nil, de
	}
	return resp, nil
}

// downloadErr is a download the server did not serve. api: the server answered with an API
// error (a server that knows the path), not a bare 404 (a server from before it).
type downloadErr struct {
	name   string
	status int
	api    bool
	msg    string
}

func (e *downloadErr) Error() string {
	if e.api {
		return fmt.Sprintf("download %s from the server: %s", e.name, e.msg)
	}
	return fmt.Sprintf("download %s from the server: %s (on the server: pitlane release fetch)", e.name, e.msg)
}

func (b BaseLoader) read(ctx context.Context, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := b.open(ctx, "GET", name)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// buildDev builds the base image of a development build: helper.Dockerfile with this very
// binary, which must then be a statically linked linux binary of the runtime's architecture (a
// cgo build needs the build host's C library, which the Debian base may not have).
func (b BaseLoader) buildDev(ctx context.Context, ref string) error {
	exe := b.Executable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	if err := devBinaryUsable(exe, b.Arch); err != nil {
		return fmt.Errorf("%s is missing, and this development build cannot be its helper: %v; "+
			"rebuild pitlane with CGO_ENABLED=0 GOOS=linux GOARCH=%s go build ./cmd/pitlane, or build the image in a Pitlane checkout "+
			"(docker build -t %s .), or set helper_image in the agent config", ref, err, b.Arch, ref)
	}
	bin, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer bin.Close()
	st, err := bin.Stat()
	if err != nil {
		return err
	}
	// The context streams to the daemon: the Dockerfile, then the binary, never all in memory.
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(helperDockerfile)), Typeflag: tar.TypeReg})
		if err == nil {
			_, err = tw.Write(helperDockerfile)
		}
		if err == nil {
			err = tw.WriteHeader(&tar.Header{Name: "pitlane", Mode: 0o755, Size: st.Size(), Typeflag: tar.TypeReg})
		}
		if err == nil {
			_, err = io.Copy(tw, bin)
		}
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	b.logf("building %s from this development build", ref)
	err = b.Docker.ImageBuild(ctx, pr, docker.BuildOptions{Tag: ref, Dockerfile: "Dockerfile", Labels: b.Labels, Platform: b.platform()}, nil)
	pr.CloseWithError(errors.New("build ended"))
	if err != nil {
		return fmt.Errorf("build %s: %w", ref, err)
	}
	return nil
}

// devBinaryUsable checks that the file is a statically linked linux ELF binary for arch (Go
// names), so it runs in the base image whatever C library that has.
func devBinaryUsable(file, arch string) error {
	f, err := elf.Open(file)
	if err != nil {
		return fmt.Errorf("it is a %s/%s binary, not a linux one", runtime.GOOS, runtime.GOARCH)
	}
	defer f.Close()
	want := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[arch]
	if f.Machine != want {
		return fmt.Errorf("it is built for %s, the container runtime is linux/%s", f.Machine, arch)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("it is dynamically linked (built with cgo)")
		}
	}
	return nil
}
