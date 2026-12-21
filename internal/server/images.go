package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/imagetar"
	"github.com/sunamity/pitlane/internal/store"
)

// Images built from project repositories (architecture §4, Images). The server stores each as
// the docker-save tar a machine uploaded, at images/<org>/<project>/<key>/<platform>-<unique>.tar
// under the data dir with a .json of its metadata next to it, and serves it to machines that lack
// it. Each upload gets its own file name, recorded with the image when it is accepted, so a late
// upload never replaces the stored one.

func (s *Server) imagesDir() string { return filepath.Join(s.opts.DataDir, "images") }

// imageDir is the directory of an image's key. Org and project names and keys are validated
// names, so they are safe path elements.
func (s *Server) imageDir(org string, im api.Image) string {
	return filepath.Join(s.imagesDir(), org, im.Project, im.Key)
}

// imageFile is where an image's tar is stored ("" when none is recorded).
func (s *Server) imageFile(org string, im api.Image) string {
	if im.File == "" || filepath.Base(im.File) != im.File {
		return ""
	}
	return filepath.Join(s.imageDir(org, im), im.File)
}

// Headers of machine.image_get: the stored image's IDs (comma-separated), the sha256 of the
// tar, the machine that built it and image_max, which bounds what loading it may write.
const (
	headerImageIDs    = "X-Pitlane-Image-Id"
	headerImageSHA256 = "X-Pitlane-Image-Sha256"
	headerImageBy     = "X-Pitlane-Image-Built-By"
	headerImageMax    = "X-Pitlane-Image-Max"
)

// submitInputs looks up what the project's builds name at the commit, and the base image the
// server serves per platform, for store.Resolve to key the builds with.
func (s *Server) submitInputs(ctx context.Context, org string, p api.Project, scope, commit string) (store.ImageInputs, string, error) {
	in := store.ImageInputs{Objects: map[string]store.GitObject{}}
	paths := store.BuildPaths(p.Spec)
	if len(paths) > 0 {
		in.Bases = s.baseImages()
	}
	lookup := slices.Clone(paths)
	if store.CacheEnabled(p, scope) {
		lookup = append(lookup, ".")
	}
	if len(lookup) == 0 {
		return in, "", nil
	}
	objs, err := s.relay.Objects(ctx, org, p.Name, commit, lookup)
	if err != nil {
		return in, "", err
	}
	for _, path := range paths {
		if o, ok := objs[path]; ok {
			in.Objects[path] = store.GitObject{Type: o.Type, Hash: o.Hash}
		}
	}
	return in, objs["."].Hash, nil
}

// baseImages identifies the base image of each platform: the sha256 of the release's base image
// tar in the downloads dir (from its SHA256SUMS, which `release fetch` verified against the
// release signature), or this server's version when it has none. Machines load that very tar,
// so a new release keys, and so rebuilds, every project image. A release fetched but not yet run
// by the server (pitlane upgrade restarts it last; --no-restart) keys nothing: until then jobs
// are keyed for the server's own release, kept in its directory, which its machines still run.
func (s *Server) baseImages() map[string]string {
	sumsFile := filepath.Join(s.opts.DownloadsDir, "SHA256SUMS")
	if cur := s.downloadsVersion(); cur != "" && s.releaseVersion() == "" && api.IsReleaseVersion(s.opts.Version) {
		if own := s.releaseFile(s.opts.Version, "SHA256SUMS"); own != "" {
			sumsFile = own
		}
	}
	b, _ := os.ReadFile(sumsFile) // none: no sums
	sums := build.ParseSums(b)
	out := map[string]string{}
	for _, p := range api.ImagePlatforms {
		if sum := sums[api.BaseImageFile(p)]; sum != "" {
			out[p] = "sha256:" + sum
		} else {
			out[p] = "version:" + s.opts.Version
		}
	}
	return out
}

// imageRequest is a machine's request about one image of a job it holds.
type imageRequest struct {
	key, platform, tag string
	job                api.Job
	build              *api.ImageBuild // the job's build with that key
}

// imageRequest checks the path and the lease: the key must be the image of one of the leased
// job's builds on that platform, so a machine reaches only images its own jobs need.
func (s *Server) imageRequest(c *call) (imageRequest, error) {
	q := c.r.URL.Query()
	r := imageRequest{key: c.r.PathValue("key"), platform: api.PlatformOf(c.r.PathValue("platform"))}
	if !api.ValidImageKey(r.key) || r.platform == "" {
		return r, api.E(api.CodeBadRequest, "", "want /v1/images/<32 hex digits>/<linux-amd64|linux-arm64>")
	}
	j, err := s.store.LeasedJob(c.r.Context(), c.org(), c.p.Machine, q.Get("job"), q.Get("lease"))
	if err != nil {
		return r, err
	}
	r.job = j
	for _, b := range j.Spec.Builds() {
		if b.Keys[r.platform] == r.key {
			r.tag, r.build = b.Tag(r.platform), b
			return r, nil
		}
	}
	return r, api.E(api.CodeNotFound, "", "job %s needs no image %s on %s", j.ID, r.key, r.platform)
}

// machineImageGet streams a built image. Until it is built it answers not_found; with wait_ms
// it first waits while another machine holds the build lease.
func (s *Server) machineImageGet(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	var im api.Image
	// The build ends with an upload or a release, or with the builder's job (it ends, is
	// requeued or loses its lease): each is a store change.
	err = s.poll(ctx, wait, func() (bool, error) {
		var err error
		im, err = s.store.Image(ctx, org, ir.key, ir.platform)
		return err != nil || im.State != api.ImageBuilding, err
	})
	if err != nil {
		return nil, err
	}
	if im.State != api.ImageBuilt {
		detail := "nobody is building it"
		if im.State == api.ImageBuilding {
			detail = "building on " + im.BuildingOn
		}
		return nil, api.E(api.CodeNotFound, "machine.image_lease", "image %s is not built yet (%s)", ir.tag, detail)
	}
	f, err := os.Open(s.imageFile(org, im))
	if im.File == "" || errors.Is(err, fs.ErrNotExist) {
		// Recorded but not on disk (e.g. a data dir restored without images/): forget it, so
		// the next machine.image_lease builds it again.
		if _, err := s.store.DeleteImages(ctx, org, ir.key, ir.platform, ""); err != nil {
			return nil, err
		}
		return nil, api.E(api.CodeNotFound, "machine.image_lease", "image %s is gone from the server's disk; build it again", ir.tag)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	settings, err := s.store.Settings(ctx, org)
	if err != nil {
		return nil, err
	}
	h := c.w.Header()
	h.Set("Content-Type", "application/x-tar")
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	h.Set(headerImageIDs, strings.Join(im.ImageIDs, ","))
	h.Set(headerImageSHA256, im.SHA256)
	h.Set(headerImageBy, im.BuiltBy)
	h.Set(headerImageMax, strconv.FormatInt(store.ImageMax(settings), 10))
	c.w.WriteHeader(http.StatusOK)
	if n, err := io.Copy(c.w, f); err != nil || n != st.Size() {
		return written, nil // the machine sees a short body and retries
	}
	if err := s.store.ImageLoaded(context.WithoutCancel(ctx), org, ir.key, ir.platform, c.p.Machine, ir.job.ID); err != nil {
		s.log.Error("image loaded", "key", ir.key, "err", err)
	}
	return written, nil
}

// machineImageInfo is the image as the server knows it (state, IDs, sha256), for a machine to
// check a copy it already has: it uses it only when its ID is one of ImageIDs.
func (s *Server) machineImageInfo(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	return s.store.Image(c.r.Context(), c.org(), ir.key, ir.platform)
}

func (s *Server) machineImageLease(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	var req api.ImageLeaseRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	st, err := s.store.Settings(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := s.mayBuild(ctx, org, c.p.Machine, ir.platform, ir.build.Bases[ir.platform], req, st); err != nil {
		if e, ok := err.(*api.Error); ok && e.Code == api.CodeBaseMismatch {
			s.markMismatched(c.r.URL.Query().Get("lease"), req.Version)
		}
		return nil, err
	}
	if err := s.store.LeaseImage(ctx, org, ir.key, ir.platform, c.p.Machine, ir.job.ID, c.r.URL.Query().Get("lease")); err != nil {
		return nil, err
	}
	return api.ImageLease{Tag: ir.tag, BuildTimeoutMs: store.BuildTimeout(st).Milliseconds(), MaxBytes: store.ImageMax(st)}, nil
}

// mayBuild decides whether machine may build images for platform: it must carry every label of
// build_labels, and build on the base the image key was computed for (keyed, recorded at submit
// from baseImages): the default helper image of its release, which is that release's base image
// tar the downloads dir keeps (its ID). A job from before the base was recorded, or keyed for a
// base no machine still runs, is built on the base the server serves now, as it always was; when
// the server serves none, machines on the server's own version build. A machine with another base
// (an older or newer release, its own helper_image) would build an image the key does not
// describe; it loads what others build. One on another release than the server's gets
// base_mismatch rather than build_refused: no builder it could wait for is coming, so it hands
// the job on (to another machine, or to itself once upgraded).
func (s *Server) mayBuild(ctx context.Context, org, machine, platform, keyed string, req api.ImageLeaseRequest, st api.Settings) error {
	refuse := func(format string, a ...any) error {
		return api.E(api.CodeBuildRefused, "machine.image_get with wait_ms: it loads the image once another machine built it", format, a...)
	}
	if len(st.BuildLabels) > 0 {
		ms, err := s.store.Machines(ctx, org)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.Name != machine {
				continue
			}
			for _, l := range st.BuildLabels {
				if !slices.Contains(m.Labels, l) {
					return refuse("%s lacks the label %s that build_labels requires of machines that build images", machine, l)
				}
			}
		}
	}
	if want := api.BaseImageRepo + ":" + req.Version; req.Version == "" || req.BaseRef != want {
		return refuse("%s builds on %q, not on the default base image of its release (%s): it may only load images", machine, req.BaseRef, want)
	}
	file := api.BaseImageFile(platform)
	// On the release whose base the key names: its own release's tar, kept after a newer one came.
	if sum, ok := strings.CutPrefix(keyed, "sha256:"); ok && api.IsReleaseVersion(req.Version) {
		if tar := s.releaseFile(req.Version, file); tar != "" && s.releaseSum(req.Version, file) == sum {
			ids, err := s.baseImageIDs(tar)
			if err != nil {
				return err
			}
			if slices.Contains(ids, req.BaseID) {
				return nil
			}
		}
	}
	ids, err := s.baseImageIDs(filepath.Join(s.opts.DownloadsDir, file))
	switch {
	case err != nil:
		return err
	case ids == nil && req.Version != s.opts.Version:
		return refuse("%s runs %s and the server %s, which keys images by its own version (it serves no base image tar): upgrade one of them", machine, req.Version, s.opts.Version)
	case ids == nil, slices.Contains(ids, req.BaseID):
		return nil
	}
	if cur := s.downloadsVersion(); cur != "" && api.IsReleaseVersion(req.Version) && req.Version != cur {
		return api.E(api.CodeBaseMismatch, "the machine hands the job on; it builds again once it runs "+cur+" (agent_upgrades)",
			"%s runs %s, and this image is keyed for the base image of another release (the server's is %s): it may not build it, and no builder is worth waiting for", machine, req.Version, cur)
	}
	return refuse("the base image of %s (%s, %s) is not the release's base image the server serves (%s): upgrade it, or the server's release files", machine, req.BaseRef, req.BaseID, file)
}

// mismatch is a job lease answered base_mismatch: the machine's version, and when.
type mismatch struct {
	version string
	at      time.Time
}

// markMismatched records that a job lease was answered base_mismatch, for machineReport; entries
// older than a day (leases never reported) go.
func (s *Server) markMismatched(lease, version string) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for l, m := range s.mismatched {
		if now.Sub(m.at) > 24*time.Hour {
			delete(s.mismatched, l)
		}
	}
	s.mismatched[lease] = mismatch{version: version, at: now}
}

// mismatchedLease is the machine version a lease was answered base_mismatch for, and forgets it.
func (s *Server) mismatchedLease(lease string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.mismatched[lease]
	delete(s.mismatched, lease)
	return m.version, ok
}

// releaseSum is file's checksum in the SHA256SUMS of a kept release, "" when it has none. `release
// fetch` verified that file against the release signature when it put it there.
func (s *Server) releaseSum(version, file string) string {
	p := s.releaseFile(version, "SHA256SUMS")
	if p == "" {
		return ""
	}
	b, _ := os.ReadFile(p)
	return build.ParseSums(b)[file]
}

// baseImageIDs is the image IDs of a base image tar of the downloads dir, nil when there is
// none. It is read once per version of the file.
func (s *Server) baseImageIDs(file string) ([]string, error) {
	st, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stamp := fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
	s.mu.Lock()
	c, ok := s.baseIDs[file]
	s.mu.Unlock()
	if ok && c.stamp == stamp {
		return c.ids, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := imagetar.Check(f, "", 0)
	if err != nil {
		return nil, fmt.Errorf("the base image %s in the downloads dir: %w", file, err)
	}
	s.mu.Lock()
	s.baseIDs[file] = baseIDs{stamp: stamp, ids: info.IDs}
	s.mu.Unlock()
	return info.IDs, nil
}

// baseIDs caches baseImageIDs for one file version.
type baseIDs struct {
	stamp string
	ids   []string
}

func (s *Server) machineImageRelease(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	return nil, s.store.ReleaseImage(c.r.Context(), c.org(), ir.key, ir.platform, c.p.Machine, ir.job.ID)
}

// machineImagePut receives the build lease holder's image: at most image_max bytes, streamed to
// disk, accepted only if it is a docker-save tar whose every image name is the image's own tag.
func (s *Server) machineImagePut(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	im, err := s.store.Image(ctx, org, ir.key, ir.platform)
	if err != nil {
		return nil, err
	}
	if im.State != api.ImageBuilding || im.BuildingOn != c.p.Machine {
		return nil, api.E(api.CodeConflict, "machine.image_lease", "%s does not hold the build lease of %s", c.p.Machine, ir.tag)
	}
	st, err := s.store.Settings(ctx, org)
	if err != nil {
		return nil, err
	}
	limit := store.ImageMax(st)
	tooLarge := api.E(api.CodeTooLarge, "make the image smaller, or raise image_max (settings.put)",
		"image %s is larger than image_max (%s)", ir.tag, api.FormatSize(limit))
	if c.r.ContentLength > limit {
		return nil, tooLarge
	}
	tmpDir := filepath.Join(s.imagesDir(), ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(tmpDir, "upload-*.tar")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name()) // a no-op once renamed into place
	sum := sha256.New()
	body := &countingReader{r: http.MaxBytesReader(c.w, c.r.Body, limit)}
	info, err := imagetar.Check(io.TeeReader(body, io.MultiWriter(f, sum)), ir.tag, limit)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return nil, tooLarge
	case err != nil:
		return nil, api.E(api.CodeBadRequest, "upload the output of GET /images/{tag}/get (docker save) of the built image",
			"image %s: %v", ir.tag, err)
	}
	// A name of its own: a late upload (its lease lost meanwhile) never touches the stored file.
	hexSum := hex.EncodeToString(sum.Sum(nil))
	up := store.Upload{Size: body.n, SHA256: hexSum, ImageIDs: info.IDs,
		File: api.PlatformSlug(ir.platform) + "-" + hexSum[:16] + "-" + newSecret("")[:8] + ".tar"}
	dst := filepath.Join(s.imageDir(org, im), up.File)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return nil, err
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return nil, err
	}
	built, err := s.store.ImageBuilt(ctx, org, ir.key, ir.platform, c.p.Machine, ir.job.ID, up)
	if err != nil {
		os.Remove(dst) // this upload's own file: the stored image, if any, is another one
		return nil, err
	}
	meta, _ := json.MarshalIndent(built, "", "  ")
	if err := os.WriteFile(strings.TrimSuffix(dst, ".tar")+".json", meta, 0o640); err != nil {
		s.log.Error("image metadata", "file", dst, "err", err)
	}
	s.log.Info("image built", "tag", ir.tag, "platform", ir.platform, "machine", c.p.Machine, "size", body.n)
	s.enforceImageQuota(ctx, org, st, ir.key, ir.platform)
	return built, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (s *Server) imagesList(c *call) (any, error) {
	return s.store.Images(c.r.Context(), c.org(), c.r.URL.Query().Get("project"))
}

func (s *Server) imagesDelete(c *call) (any, error) {
	key := c.r.PathValue("key")
	if !api.ValidImageKey(key) {
		return nil, api.E(api.CodeBadRequest, "images.list", "image key %q is not 32 hex digits", key)
	}
	platform := ""
	if slug := c.r.URL.Query().Get("platform"); slug != "" {
		if platform = api.PlatformOf(slug); platform == "" {
			return nil, api.E(api.CodeBadRequest, "", "platform %q: want linux-amd64 or linux-arm64", slug)
		}
	}
	removed, err := s.store.DeleteImages(c.r.Context(), c.org(), key, platform, c.p.Name)
	if err != nil {
		return nil, err
	}
	s.removeImageFiles(c.org(), removed)
	return emptyIfNil(removed), nil
}

// removeImageFiles deletes the stored files of images (and their key directory once empty).
func (s *Server) removeImageFiles(org string, ims []api.Image) {
	for _, im := range ims {
		if file := s.imageFile(org, im); file != "" {
			for _, f := range []string{file, strings.TrimSuffix(file, ".tar") + ".json"} {
				if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
					s.log.Error("removing an image file", "file", f, "err", err)
				}
			}
		}
		os.Remove(s.imageDir(org, im)) // only when empty
	}
}

// retainImages applies the image retention: images unused for image_retention go, except each
// project's newest image_keep keys.
func (s *Server) retainImages(ctx context.Context, org string, st api.Settings, now time.Time) {
	s.sweepUploads(now.Add(-staleUpload))
	if keepFor, keep := store.ImageRetention(st); keepFor > 0 {
		removed, err := s.store.RetainImages(ctx, org, now.Add(-keepFor), keep)
		if err != nil {
			s.log.Error("retention: images", "err", err)
		}
		s.removeImageFiles(org, removed)
		if len(removed) > 0 {
			s.log.Info("retention: removed old images", "images", len(removed))
		}
	}
	s.enforceImageQuota(ctx, org, st, "", "")
}

// enforceImageQuota keeps the stored images within images_total_max, sparing keepKey on
// keepPlatform (an image just stored).
func (s *Server) enforceImageQuota(ctx context.Context, org string, st api.Settings, keepKey, keepPlatform string) {
	limit := store.ImagesTotalMax(st)
	if limit == 0 {
		return
	}
	evicted, err := s.store.EvictImages(ctx, org, limit, keepKey, keepPlatform)
	if err != nil {
		s.log.Error("images: quota", "err", err)
	}
	s.removeImageFiles(org, evicted)
	if len(evicted) > 0 {
		s.log.Info("images: over images_total_max, removed the least recently used", "images", len(evicted), "limit", api.FormatSize(limit))
	}
}

// staleUpload is how old an unfinished upload's temporary file must be before the hourly
// pass deletes it (an upload of image_max at a slow link still finishes well within it).
const staleUpload = 6 * time.Hour

// sweepUploads deletes temporary upload files (images and attachments) last written before
// cutoff (zero: all of them, at startup, when no upload runs).
func (s *Server) sweepUploads(cutoff time.Time) {
	sweepFiles(filepath.Join(s.imagesDir(), ".tmp"), cutoff, nil)
	sweepFiles(filepath.Join(s.attachmentsDir(), ".tmp"), cutoff, nil)
	s.caches.SweepTmp(cutoff)
	s.snapshots.SweepTmp(cutoff)
}

// sweepFiles deletes the regular files in dir last written before cutoff (zero: all), except
// those keep names.
func sweepFiles(dir string, cutoff time.Time, keep map[string]bool) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && !keep[e.Name()] && (cutoff.IsZero() || fi.ModTime().Before(cutoff)) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// imagesUsage is the disk the stored images take.
func (s *Server) imagesUsage() (int64, error) { return dirSize(s.imagesDir()) }

// dirSize is the bytes of the files under dir (0 when it does not exist).
func dirSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			total += fi.Size()
		}
		return err
	})
	return total, err
}
