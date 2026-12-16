package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/imagetar"
)

// Images built from the repository (architecture §4, Images): a job whose spec carries an
// ImageBuild needs the image tagged ImageBuild.Tag(<this runtime's platform>). The agent uses it
// when present, else loads it from the server, else builds it under the server's build lease
// (one machine per key) and uploads it; while another machine builds it, it waits.

// LabelImage carries the image key on the images the agent builds.
const LabelImage = "dev.pitlane.image"

// imageWait is how long one wait for another machine's build long-polls the server.
const imageWait = 30 * time.Second

// noBuilderWaitDefault is how long a machine that may not build an image waits for another
// machine to start building it before the job fails.
const noBuilderWaitDefault = 10 * time.Minute

func (a *Agent) noBuilderWait() time.Duration {
	if a.noBuilderWaitFor > 0 {
		return a.noBuilderWaitFor
	}
	return noBuilderWaitDefault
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
// The server's record of the image is the truth: a local copy is used only while the server
// has the image built and the copy's ID is one of its image IDs; any other copy is removed and
// the image loaded (or built) again. One job at a time per image on this machine.
func (j *job) ensureBuilt(ctx context.Context, b *api.ImageBuild, wsVol string) (*api.JobImage, error) {
	a, platform := j.a, j.a.platform
	key, tag := b.Keys[platform], b.Tag(platform)
	if key == "" {
		return nil, jobFault{fmt.Errorf("the job's build has no image key for this machine's platform %s", platform)}
	}
	mu := a.lockFor(a.imgLock, tag)
	mu.Lock()
	defer mu.Unlock()

	waiting := ""
	var refusedSince time.Time
	for {
		info, err := j.imageInfo(ctx, key)
		if err != nil && !isCode(err, api.CodeNotFound) {
			return nil, err
		}
		built := err == nil && info.State == api.ImageBuilt
		if local, err := a.dk.ImageInspect(ctx, tag); err == nil {
			if built && slices.Contains(info.ImageIDs, local.ID) {
				a.touchImages(tag)
				if waiting == "" {
					j.logf("image %s is on this machine", tag)
				}
				return &api.JobImage{Tag: tag, Source: api.ImageSourceLocal}, nil
			}
			why := "the server no longer has it"
			if built {
				why = "it is not the image the server has (another ID)"
			}
			j.logf("removing this machine's copy of %s: %s", tag, why)
			if err := a.dk.ImageUntag(ctx, a.owned(), tag); err != nil {
				return nil, fmt.Errorf("remove image %s: %w", tag, err)
			}
		} else if !docker.IsNotFound(err) {
			return nil, fmt.Errorf("inspect image %s: %w", tag, err)
		}
		wait := time.Duration(0)
		if waiting != "" {
			wait = imageWait
		}
		if built || waiting != "" {
			im, err := j.loadImage(ctx, key, tag, wait)
			if err == nil {
				return im, nil
			}
			if !isCode(err, api.CodeNotFound) {
				return nil, err
			}
		}
		refusal := a.buildRefusal()
		var lease api.ImageLease
		if refusal == "" {
			lease, err = j.leaseImage(ctx, key)
			if e, ok := asAPIError(err); ok && e.Code == api.CodeBuildRefused {
				refusal, err = e.Message, nil
			}
		}
		switch {
		case refusal != "":
			// Another machine has to build it: wait while one does; give up when none has
			// started within noBuilderWait. A draining machine does not hold the job (and its
			// upgrade) meanwhile: the job goes back to the queue.
			a.mu.Lock()
			draining := a.draining()
			a.mu.Unlock()
			if draining && info.State != api.ImageBuilding {
				return nil, errUpgrading{fmt.Sprintf("image %s is not built, and this machine may not build it (%s)", tag, refusal)}
			}
			if info.State == api.ImageBuilding || refusedSince.IsZero() {
				refusedSince = time.Now()
			}
			if waiting != refusal {
				waiting = refusal
				j.logf("%s; waiting for another machine to build %s", refusal, tag)
			}
			if time.Since(refusedSince) > a.noBuilderWait() {
				return nil, jobFault{fmt.Errorf("image %s is not built, and no machine that may build it did within %s (%s)", tag, a.noBuilderWait(), refusal)}
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		case err == nil:
			return j.buildImage(ctx, b, key, tag, wsVol, lease)
		case isCode(err, api.CodeBaseMismatch):
			// The image is keyed for another release's base: no machine on this one may build it,
			// so no builder is worth waiting for. When this machine upgrades (the server asks at
			// its next host report, if agent_upgrades is on and it is its turn) the job goes back
			// to the queue once it drains; otherwise it fails as an infrastructure error, which the
			// server retries on another machine (no strike toward quarantine).
			e, _ := asAPIError(err)
			j.logf("%s; waiting up to %s for this machine's upgrade", e.Message, a.upgradeOfferWait())
			if a.awaitDrain(ctx, a.upgradeOfferWait()) {
				return nil, errUpgrading{fmt.Sprintf("image %s is not built, and this machine's release may not build it (%s)", tag, e.Message)}
			}
			if ctx.Err() == nil {
				return nil, fmt.Errorf("image %s is not built, and this machine may not build it: %s", tag, e.Message)
			}
		case isCode(err, api.CodeImageBuilding):
			if e, _ := asAPIError(err); waiting != e.Message {
				waiting = e.Message
				j.logf("%s; waiting for it", waiting)
			}
		case isCode(err, api.CodeConflict): // built meanwhile: load it, after a breath
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		default:
			return nil, fmt.Errorf("image %s: %w", tag, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, context.Cause(ctx)
		}
	}
}

// buildRefusal says why this machine may not build images, "" when it may. Builds run in the
// runtime's classic builder, which takes resource limits but no pids limit, capability drop or
// no-new-privileges. On a Linux host, cgroup_parent (a slice with TasksMax= and MemoryMax=) is
// what bounds them, so a build needs it, or allow_unbounded_builds. On macOS and Windows the
// runtime runs in a VM whose limits are the cap: builds are allowed, with a warning once.
func (a *Agent) buildRefusal() string {
	switch {
	case runtime.GOOS != "linux":
		a.vmBuildWarning.Do(func() {
			a.logf("warning: image builds run in the container runtime's VM without a pids limit or capability drop; the VM's CPU and memory are their cap")
		})
		return ""
	case a.cfg.CgroupParent != "" || a.cfg.AllowUnboundedBuilds:
		return ""
	}
	return "this machine builds no images without cgroup_parent (a slice with TasksMax= and MemoryMax= bounds builds) or allow_unbounded_builds: true in its agent config"
}

// imageInfo is the image as the server knows it (machine.image_info); not_found when the server
// has no record of it.
func (j *job) imageInfo(ctx context.Context, key string) (api.Image, error) {
	var im api.Image
	resp, err := j.a.mc.do(ctx, "GET", imagePath(key, j.a.platform, "info"), j.imageQuery(), nil, "")
	if err != nil {
		if revoked(err) {
			j.cancel(errStale)
			return im, errStale
		}
		return im, err
	}
	defer resp.Body.Close()
	return im, json.NewDecoder(resp.Body).Decode(&im)
}

// downloadError is a failed or corrupt download: worth another attempt.
type downloadError struct{ err error }

func (e downloadError) Error() string { return e.err.Error() }
func (e downloadError) Unwrap() error { return e.err }

// loadAttempts is how often a download is tried before the job fails.
const loadAttempts = 3

// loadImage downloads the image from the server (waiting up to wait while another machine
// builds it), checks it and loads it. A download that breaks off or arrives corrupt is tried
// again (loadAttempts in all, with a pause between). Code not_found: not built yet.
func (j *job) loadImage(ctx context.Context, key, tag string, wait time.Duration) (*api.JobImage, error) {
	for attempt := 1; ; attempt++ {
		im, err := j.loadOnce(ctx, key, tag, wait)
		var de downloadError
		if err == nil || !errors.As(err, &de) || attempt == loadAttempts || ctx.Err() != nil {
			return im, err
		}
		j.logf("downloading %s failed (attempt %d of %d): %v; trying again", tag, attempt, loadAttempts, err)
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
		wait = 0
	}
}

// loadOnce downloads the image into a file of the work dir, verifying its sha256 as it streams,
// checks the tar (imagetar: one image with exactly the tag, nothing outside it, at most
// image_max when extracted) and that it is the image the server describes, then loads it and
// checks the runtime now holds exactly that image under the tag.
func (j *job) loadOnce(ctx context.Context, key, tag string, wait time.Duration) (*api.JobImage, error) {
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
		if _, isAPI := asAPIError(err); !isAPI {
			return nil, downloadError{err}
		}
		return nil, err
	}
	defer resp.Body.Close()
	t := time.Now()
	builtBy := resp.Header.Get("X-Pitlane-Image-Built-By")
	ids := strings.Split(resp.Header.Get("X-Pitlane-Image-Id"), ",")
	wantSum := resp.Header.Get("X-Pitlane-Image-Sha256")
	maxSize, _ := strconv.ParseInt(resp.Header.Get("X-Pitlane-Image-Max"), 10, 64)
	j.logf("loading image %s from the server (%s, built on %s)", tag, api.FormatSize(resp.ContentLength), builtBy)

	f, err := os.CreateTemp(a.cfg.WorkDir, "image-*.tar")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), resp.Body)
	switch {
	case err != nil:
		return nil, downloadError{fmt.Errorf("download %s: %w", tag, err)}
	case resp.ContentLength >= 0 && n != resp.ContentLength:
		return nil, downloadError{fmt.Errorf("download %s: %d of %d bytes", tag, n, resp.ContentLength)}
	case wantSum == "" || hex.EncodeToString(sum.Sum(nil)) != wantSum:
		return nil, downloadError{fmt.Errorf("download %s: its sha256 is not the server's %q", tag, wantSum)}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	info, err := imagetar.Check(f, tag, maxSize)
	if err != nil {
		return nil, fmt.Errorf("the server's image %s does not pass the check: %w", tag, err)
	}
	if !slices.ContainsFunc(ids, info.Matches) {
		return nil, fmt.Errorf("the server's image %s holds %v, not the image it describes (%v)", tag, info.IDs, ids)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := a.dk.ImageLoad(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("load image %s: %w", tag, err)
	}
	if !slices.Equal(names, []string{tag}) {
		return nil, fmt.Errorf("load image %s: docker loaded %v", tag, names)
	}
	if ii, err := a.dk.ImageInspect(ctx, tag); err != nil || !slices.Contains(ids, ii.ID) {
		a.dk.ImageUntag(context.WithoutCancel(ctx), a.owned(), tag)
		return nil, fmt.Errorf("load image %s: the runtime holds %s, not %v (%v)", tag, ii.ID, ids, err)
	}
	a.touchImages(tag)
	j.logf("loaded %s in %s", tag, time.Since(t).Round(100*time.Millisecond))
	return &api.JobImage{Tag: tag, Source: api.ImageSourceLoaded, BuiltBy: builtBy}, nil
}

// leaseImage asks for the build lease, saying which base this machine would build on.
func (j *job) leaseImage(ctx context.Context, key string) (api.ImageLease, error) {
	var l api.ImageLease
	a := j.a
	req := api.ImageLeaseRequest{BaseRef: a.cfg.HelperImage, Version: Version}
	if ii, err := a.dk.ImageInspect(ctx, a.cfg.HelperImage); err == nil {
		req.BaseID = ii.ID
	}
	body, _ := json.Marshal(req)
	resp, err := a.mc.do(ctx, "POST", imagePath(key, a.platform, "lease"), j.imageQuery(), bytes.NewReader(body), "application/json")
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

	dockerfile, inside := b.DockerfileInContext()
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
	err := j.withBuildContext(bctx, b, wsVol, inside, func(tarball io.Reader) error {
		return a.dk.ImageBuild(bctx, tarball, docker.BuildOptions{
			Tag: tag, Dockerfile: dockerfile, Args: args, Labels: labels, Platform: a.platform,
			Memory: memory, CPUs: j.l.Spec.Cost.CPUs, CgroupParent: a.cfg.CgroupParent,
		}, out)
	})
	out.Flush()
	took := time.Since(t).Round(100 * time.Millisecond)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, context.Cause(ctx)
		case bctx.Err() != nil:
			return nil, jobFault{fmt.Errorf("image build failed: build_timeout of %s reached", timeout)}
		}
		var de *docker.Error
		if errors.As(err, &de) {
			j.logf("image build failed after %s: %s", took, de.Message)
			return nil, jobFault{fmt.Errorf("image build failed: %s", de.Message)}
		}
		return nil, fmt.Errorf("build image %s: %w", tag, err)
	}
	j.logf("built %s in %s", tag, took)
	a.touchImages(tag)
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
func (j *job) withBuildContext(ctx context.Context, b *api.ImageBuild, wsVol string, inside bool, fn func(io.Reader) error) error {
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
		err = fmt.Errorf("build context %s: %w", b.Context, err)
		if docker.IsNotFound(err) { // no such directory in the repository
			err = jobFault{err}
		}
		return err
	}
	defer src.Close()
	var dockerfile []byte
	if !inside {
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
		err = fmt.Errorf("dockerfile %s: %w", file, err)
		if docker.IsNotFound(err) {
			err = jobFault{err}
		}
		return nil, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	h, err := tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg {
		return nil, jobFault{fmt.Errorf("dockerfile %s: not a regular file in the workspace", file)}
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
