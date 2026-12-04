package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/store"
)

// Images built from the repository (architecture §4, Images): a job whose spec carries an
// ImageBuild needs the image tagged ImageBuild.Tag(<this runtime's platform>). The agent uses it
// when present, else loads it from the server, else builds it under the server's build lease
// (one machine per key) and uploads it; while another machine builds it, it waits.

// LabelImage carries the image key on the images the agent builds.
const LabelImage = "dev.pitlane.image"

// imageWait is how long one wait for another machine's build long-polls the server.
const imageWait = 30 * time.Second

// errBuildFailed marks a failed image build: the job ends in state error with this reason.
var errBuildFailed = errors.New("image build failed")

// buildError is a failed build with docker's message.
type buildError struct{ msg string }

func (e *buildError) Error() string { return "image build failed: " + e.msg }
func (e *buildError) Is(target error) bool {
	return target == errBuildFailed
}

func imagePath(key, platform, leaf string) string {
	p := "/v1/images/" + url.PathEscape(key) + "/" + api.PlatformSlug(platform)
	if leaf != "" {
		p += "/" + leaf
	}
	return p
}

func (j *job) imageQuery() url.Values {
	return url.Values{"job": {j.l.JobID}, "lease": {j.l.LeaseID}}
}

// ensureBuilt makes the image of build b present on this machine and says where it came from.
// One job at a time per image on this machine: a second job of the project finds it present.
func (j *job) ensureBuilt(ctx context.Context, b *api.ImageBuild, wsVol string) (*api.JobImage, error) {
	a, platform := j.a, j.a.platform
	key, tag := b.Keys[platform], b.Tag(platform)
	if key == "" {
		return nil, fmt.Errorf("the job's build has no image key for this machine's platform %s", platform)
	}
	mu := a.lockFor(a.imgLock, tag)
	mu.Lock()
	defer mu.Unlock()

	waiting := ""
	for {
		if ok, err := a.dk.ImageExists(ctx, tag); err != nil {
			return nil, fmt.Errorf("inspect image %s: %w", tag, err)
		} else if ok {
			if waiting == "" {
				j.logf("image %s is on this machine", tag)
			}
			return &api.JobImage{Tag: tag, Source: api.ImageSourceLocal}, nil
		}
		wait := time.Duration(0)
		if waiting != "" {
			wait = imageWait
		}
		im, err := j.loadImage(ctx, key, tag, wait)
		if err == nil {
			return im, nil
		}
		if !isCode(err, api.CodeNotFound) {
			return nil, err
		}
		lease, err := j.leaseImage(ctx, key)
		switch {
		case err == nil:
			return j.buildImage(ctx, b, key, tag, wsVol, lease)
		case isCode(err, api.CodeImageBuilding):
			if e, _ := asAPIError(err); waiting != e.Message {
				waiting = e.Message
				j.logf("%s; waiting for it", waiting)
			}
		case isCode(err, api.CodeConflict): // built meanwhile: load it
		default:
			return nil, fmt.Errorf("image %s: %w", tag, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, context.Cause(ctx)
		}
	}
}

// loadImage downloads the image from the server (waiting up to wait while another machine
// builds it) and loads it into the container runtime, streamed. Code not_found: not built yet.
func (j *job) loadImage(ctx context.Context, key, tag string, wait time.Duration) (*api.JobImage, error) {
	a := j.a
	q := j.imageQuery()
	if wait > 0 {
		q.Set("wait_ms", strconv.FormatInt(wait.Milliseconds(), 10))
	}
	resp, err := a.mc.do(ctx, "GET", imagePath(key, a.platform, ""), q, nil, "")
	if err != nil {
		if revoked(err) {
			j.cancel(errStale)
			return nil, errStale
		}
		return nil, err
	}
	defer resp.Body.Close()
	t := time.Now()
	builtBy := resp.Header.Get("X-Pitlane-Image-Built-By")
	j.logf("loading image %s from the server (%s, built on %s)", tag, api.FormatSize(resp.ContentLength), builtBy)
	if _, err := a.dk.ImageLoad(ctx, resp.Body); err != nil {
		return nil, fmt.Errorf("load image %s: %w", tag, err)
	}
	if ok, err := a.dk.ImageExists(ctx, tag); err != nil || !ok {
		return nil, fmt.Errorf("load image %s: the server's image did not provide the tag (%v)", tag, err)
	}
	j.logf("loaded %s in %s", tag, time.Since(t).Round(100*time.Millisecond))
	return &api.JobImage{Tag: tag, Source: api.ImageSourceLoaded, BuiltBy: builtBy}, nil
}

func (j *job) leaseImage(ctx context.Context, key string) (api.ImageLease, error) {
	var l api.ImageLease
	resp, err := j.a.mc.do(ctx, "POST", imagePath(key, j.a.platform, "lease"), j.imageQuery(), nil, "")
	if err != nil {
		return l, err
	}
	defer resp.Body.Close()
	return l, json.NewDecoder(resp.Body).Decode(&l)
}

func (j *job) releaseImage(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if resp, err := j.a.mc.do(ctx, "DELETE", imagePath(key, j.a.platform, "lease"), j.imageQuery(), nil, ""); err == nil {
		resp.Body.Close()
	}
}

// buildImage builds the image from the job's workspace under the build lease, then uploads it.
// The build has its own timeout (build_timeout) and does not count against the job's.
func (j *job) buildImage(ctx context.Context, b *api.ImageBuild, key, tag, wsVol string, lease api.ImageLease) (*api.JobImage, error) {
	a := j.a
	uploaded := false
	defer func() {
		if !uploaded {
			j.releaseImage(key) // another machine may try
		}
	}()
	timeout := time.Duration(lease.BuildTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dockerfile, inside := store.DockerfileInContext(*b)
	if !inside {
		dockerfile = outsideDockerfile
	}
	args := map[string]string{}
	for k, v := range b.Args {
		args[k] = v
	}
	// The base image is always the machine's own (never a registry's): PITLANE_BASE, and BASE
	// unless the project sets it.
	args[api.BuildArgBase] = a.cfg.HelperImage
	if _, ok := args["BASE"]; !ok {
		args["BASE"] = a.cfg.HelperImage
	}
	labels := a.baseLabels()
	labels[LabelProject], labels[LabelImage] = b.Project, key
	memory, _ := api.ParseSize(j.l.Spec.Cost.Memory)

	// `FROM pitlane-base` (no tag) means the machine's base image, never Docker Hub's.
	if latest := api.BaseImageRepo + ":latest"; a.cfg.HelperImage != latest {
		if err := a.dk.ImageTag(bctx, a.cfg.HelperImage, latest); err != nil {
			return nil, fmt.Errorf("tag the base image as %s: %w", latest, err)
		}
	}
	j.logf("building image %s on %s from %s (dockerfile %s)", tag, a.platform, b.Context, b.Dockerfile)
	t := time.Now()
	out := &lineWriter{line: func(s string) { j.logf("build: %s", s) }}
	err := j.withBuildContext(bctx, b, wsVol, func(tarball io.Reader) error {
		_, err := a.dk.ImageBuild(bctx, tarball, docker.BuildOptions{
			Tag: tag, Dockerfile: dockerfile, Args: args, Labels: labels, Platform: a.platform,
			Memory: memory, CPUs: j.l.Spec.Cost.CPUs, CgroupParent: a.cfg.CgroupParent,
		}, out)
		return err
	})
	out.Flush()
	took := time.Since(t).Round(100 * time.Millisecond)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, context.Cause(ctx)
		case bctx.Err() != nil:
			return nil, &buildError{msg: fmt.Sprintf("build_timeout of %s reached", timeout)}
		}
		var de *docker.Error
		if errors.As(err, &de) {
			j.logf("image build failed after %s: %s", took, de.Message)
			return nil, &buildError{msg: de.Message}
		}
		return nil, fmt.Errorf("build image %s: %w", tag, err)
	}
	j.logf("built %s in %s", tag, took)
	img := &api.JobImage{Tag: tag, Source: api.ImageSourceBuilt, BuiltBy: a.cfg.Name, BuildMs: time.Since(t).Milliseconds()}

	// Upload it for the other machines. A failed upload does not fail the job: it runs with
	// the image built here, and other machines build it themselves.
	t = time.Now()
	im, err := j.uploadImage(bctx, key, tag)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		j.logf("warning: uploading image %s failed (%v); other machines will build it themselves", tag, err)
		return img, nil
	}
	uploaded = true
	j.logf("uploaded %s (%s) in %s", tag, api.FormatSize(im.Size), time.Since(t).Round(100*time.Millisecond))
	return img, nil
}

// uploadImage streams `docker save` of the image to the server.
func (j *job) uploadImage(ctx context.Context, key, tag string) (api.Image, error) {
	var im api.Image
	rc, err := j.a.dk.ImageSave(ctx, tag)
	if err != nil {
		return im, err
	}
	defer rc.Close()
	resp, err := j.a.mc.do(ctx, "PUT", imagePath(key, j.a.platform, ""), j.imageQuery(), rc, "application/x-tar")
	if err != nil {
		return im, err
	}
	defer resp.Body.Close()
	return im, json.NewDecoder(resp.Body).Decode(&im)
}

// outsideDockerfile is where a Dockerfile from outside the context goes in the context tar.
const outsideDockerfile = ".pitlane.Dockerfile"

// withBuildContext streams the build context to fn: the context directory of the job's
// workspace, read through a created (never started) helper container that mounts the
// workspace volume, re-rooted at the context, without .git, plus the Dockerfile when it lies
// outside the context.
func (j *job) withBuildContext(ctx context.Context, b *api.ImageBuild, wsVol string, fn func(io.Reader) error) error {
	a := j.a
	id, err := a.createContainer(ctx, "", docker.ContainerConfig{
		Image:      a.cfg.HelperImage,
		Entrypoint: []string{},
		Cmd:        []string{"true"},
		Labels:     j.labels,
		HostConfig: docker.HostConfig{Mounts: []docker.Mount{{Type: "volume", Source: wsVol, Target: pathWorkspace, ReadOnly: true}}},
	})
	if id != "" {
		defer a.dk.ContainerRemove(context.WithoutCancel(ctx), a.owned(), id)
	}
	if err != nil {
		return fmt.Errorf("build context: %w", err)
	}
	src, err := a.dk.ContainerArchive(ctx, id, path.Join(pathWorkspace, b.Context)+"/.")
	if err != nil {
		return fmt.Errorf("build context %s: %w", b.Context, err)
	}
	defer src.Close()
	var dockerfile []byte
	if _, inside := store.DockerfileInContext(*b); !inside {
		if dockerfile, err = j.readWorkspaceFile(ctx, id, b.Dockerfile); err != nil {
			return err
		}
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(rerootTar(src, pw, dockerfile)) }()
	err = fn(pr)
	pr.CloseWithError(errors.New("build ended"))
	return err
}

// readWorkspaceFile reads one file of the workspace (a Dockerfile, so small) through the helper
// container.
func (j *job) readWorkspaceFile(ctx context.Context, id, file string) ([]byte, error) {
	rc, err := j.a.dk.ContainerArchive(ctx, id, path.Join(pathWorkspace, file))
	if err != nil {
		return nil, fmt.Errorf("dockerfile %s: %w", file, err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	h, err := tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("dockerfile %s: not a regular file in the workspace", file)
	}
	return io.ReadAll(io.LimitReader(tr, 1<<20))
}

// rerootTar copies the archive of "<dir>/." (entries "./x") to w as the build context: entries
// relative to the context root, without the root itself and without a top-level .git. A
// Dockerfile from outside the context is added as outsideDockerfile.
func rerootTar(r io.Reader, w io.Writer, dockerfile []byte) error {
	tr, tw := tar.NewReader(r), tar.NewWriter(w)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." || name == ".git" || name == ".git/" || strings.HasPrefix(name, ".git/") {
			continue
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	if dockerfile != nil {
		if err := tw.WriteHeader(&tar.Header{Name: outsideDockerfile, Mode: 0o644, Size: int64(len(dockerfile)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(dockerfile); err != nil {
			return err
		}
	}
	return tw.Close()
}

// lineWriter calls line for every complete line written to it; Flush passes on the rest.
type lineWriter struct {
	buf  bytes.Buffer
	line func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		i := bytes.IndexByte(w.buf.Bytes(), '\n')
		if i < 0 {
			return len(p), nil
		}
		if s := strings.TrimRight(string(w.buf.Next(i+1)), "\r\n"); strings.TrimSpace(s) != "" {
			w.line(s)
		}
	}
}

// Flush passes on a last line without a newline.
func (w *lineWriter) Flush() {
	if s := strings.TrimSpace(w.buf.String()); s != "" {
		w.line(s)
	}
	w.buf.Reset()
}
