package server

import (
	"archive/tar"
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
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/store"
)

// Images built from project repositories (architecture §4, Images). The server stores each as
// the docker-save tar a machine uploaded, at images/<org>/<project>/<key>/<platform>.tar under the
// data dir with a .json of its metadata next to it, and serves it to machines that lack it.

func (s *Server) imagesDir() string { return filepath.Join(s.opts.DataDir, "images") }

// imageFile is where an image's tar is stored. Project names and keys are validated names, so
// they are safe path elements.
func (s *Server) imageFile(org string, im api.Image) string {
	return filepath.Join(s.imagesDir(), org, im.Project, im.Key, api.PlatformSlug(im.Platform)+".tar")
}

// imageInputs looks up what the project's builds name at the commit, and the base image the
// server serves per platform, for store.Resolve to key the builds with.
func (s *Server) imageInputs(ctx context.Context, org string, p api.Project, commit string) (store.ImageInputs, error) {
	in := store.ImageInputs{Objects: map[string]store.GitObject{}}
	paths := store.BuildPaths(p.Spec)
	if len(paths) == 0 {
		return in, nil
	}
	in.Bases = s.baseImages()
	objs, err := s.relay.Objects(ctx, org, p.Name, commit, paths)
	if err != nil {
		return in, err
	}
	for path, o := range objs {
		in.Objects[path] = store.GitObject{Type: o.Type, Hash: o.Hash}
	}
	return in, nil
}

// baseImages identifies the base image of each platform: the sha256 of the release's base image
// tar in the downloads dir (from its SHA256SUMS, which `release fetch` verified against the
// release signature), or this server's version when it has none. Machines load that very tar,
// so a new release keys, and so rebuilds, every project image.
func (s *Server) baseImages() map[string]string {
	b, _ := os.ReadFile(filepath.Join(s.opts.DownloadsDir, "SHA256SUMS")) // none: no sums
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
			r.tag = b.Tag(r.platform)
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
	if errors.Is(err, fs.ErrNotExist) {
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
	h := c.w.Header()
	h.Set("Content-Type", "application/x-tar")
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	h.Set("X-Pitlane-Image-Built-By", im.BuiltBy)
	c.w.WriteHeader(http.StatusOK)
	if n, err := io.Copy(c.w, f); err != nil || n != st.Size() {
		return written, nil // the machine sees a short body and retries
	}
	if err := s.store.ImageLoaded(context.WithoutCancel(ctx), org, ir.key, ir.platform, c.p.Machine, ir.job.ID); err != nil {
		s.log.Error("image loaded", "key", ir.key, "err", err)
	}
	return written, nil
}

func (s *Server) machineImageLease(c *call) (any, error) {
	ir, err := s.imageRequest(c)
	if err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	st, err := s.store.Settings(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := s.store.LeaseImage(ctx, org, ir.key, ir.platform, c.p.Machine, ir.job.ID, c.r.URL.Query().Get("lease")); err != nil {
		return nil, err
	}
	return api.ImageLease{Tag: ir.tag, BuildTimeoutMs: store.BuildTimeout(st).Milliseconds(), MaxBytes: store.ImageMax(st)}, nil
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
	err = checkImageTar(io.TeeReader(body, io.MultiWriter(f, sum)), ir.tag)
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
	dst := s.imageFile(org, im)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return nil, err
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return nil, err
	}
	mine, _ := os.Stat(dst)
	hexSum := hex.EncodeToString(sum.Sum(nil))
	built, err := s.store.ImageBuilt(ctx, org, ir.key, ir.platform, c.p.Machine, ir.job.ID, body.n, hexSum)
	if err != nil {
		// The lease was lost during the upload: remove the file only while it is still this
		// upload's, not one a newer holder stored meanwhile.
		if now, serr := os.Stat(dst); serr == nil && mine != nil && os.SameFile(mine, now) {
			os.Remove(dst)
		}
		return nil, err
	}
	meta, _ := json.MarshalIndent(built, "", "  ")
	if err := os.WriteFile(strings.TrimSuffix(dst, ".tar")+".json", meta, 0o640); err != nil {
		s.log.Error("image metadata", "file", dst, "err", err)
	}
	s.log.Info("image built", "tag", ir.tag, "platform", ir.platform, "machine", c.p.Machine, "size", body.n)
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

// maxImageMeta caps the JSON files of a docker-save tar the server reads.
const maxImageMeta = 1 << 20

// checkImageTar reads a docker-save tar to its end and checks that it is one: every entry is a
// directory, a regular file or a symlink at a clean relative path, manifest.json describes
// exactly one image, and every image name the tar carries (manifest.json RepoTags, the OCI
// index's image names, the legacy repositories file) is tag. So `docker load` of it can only
// add that one tag on a machine, never move another.
func checkImageTar(r io.Reader, tag string) error {
	tr := tar.NewReader(r)
	meta := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("not a tar: %w", err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		if clean := strings.TrimSuffix(name, "/"); clean != "" && (!filepath.IsLocal(clean) || path.Clean(clean) != clean) {
			return fmt.Errorf("entry %q is not a clean relative path", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		default:
			return fmt.Errorf("entry %q has type %q; a docker-save tar has only directories, files and symlinks", h.Name, h.Typeflag)
		}
		switch name {
		case "manifest.json", "index.json", "repositories":
			b, err := io.ReadAll(io.LimitReader(tr, maxImageMeta+1))
			if err != nil {
				return err
			}
			if len(b) > maxImageMeta {
				return fmt.Errorf("%s is over %d bytes", name, maxImageMeta)
			}
			meta[name] = b
		}
	}
	// The end-of-archive blocks may be followed by padding: read it, so the whole body is stored.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return checkImageNames(meta, tag)
}

func checkImageNames(meta map[string][]byte, tag string) error {
	b, ok := meta["manifest.json"]
	if !ok {
		return errors.New("no manifest.json: not a docker-save tar")
	}
	var manifest []struct {
		RepoTags []string `json:"RepoTags"`
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		return fmt.Errorf("manifest.json: %w", err)
	}
	if len(manifest) != 1 || !slices.Equal(manifest[0].RepoTags, []string{tag}) {
		var got []string
		for _, m := range manifest {
			got = append(got, m.RepoTags...)
		}
		return fmt.Errorf("it must hold exactly one image tagged %s; manifest.json has %d image(s) tagged %v", tag, len(manifest), got)
	}
	repo, ref, _ := strings.Cut(tag, ":")
	if b, ok := meta["index.json"]; ok {
		var index struct {
			Manifests []struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(b, &index); err != nil {
			return fmt.Errorf("index.json: %w", err)
		}
		for _, m := range index.Manifests {
			if n, ok := m.Annotations["io.containerd.image.name"]; ok && n != tag {
				return fmt.Errorf("index.json names image %q, want %s", n, tag)
			}
			if n, ok := m.Annotations["org.opencontainers.image.ref.name"]; ok && n != ref && n != tag {
				return fmt.Errorf("index.json names reference %q, want %s", n, ref)
			}
		}
	}
	if b, ok := meta["repositories"]; ok {
		var repos map[string]map[string]string
		if err := json.Unmarshal(b, &repos); err != nil {
			return fmt.Errorf("repositories: %w", err)
		}
		for r, tags := range repos {
			for t := range tags {
				if r != repo || t != ref {
					return fmt.Errorf("repositories names %s:%s, want %s", r, t, tag)
				}
			}
		}
	}
	return nil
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
		file := s.imageFile(org, im)
		for _, f := range []string{file, strings.TrimSuffix(file, ".tar") + ".json"} {
			if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				s.log.Error("removing an image file", "file", f, "err", err)
			}
		}
		os.Remove(filepath.Dir(file)) // only when empty
	}
}

// retainImages applies the image retention: images unused for image_retention go, except each
// project's newest image_keep keys.
func (s *Server) retainImages(ctx context.Context, org string, st api.Settings, now time.Time) {
	keepFor, keep := store.ImageRetention(st)
	if keepFor == 0 {
		return
	}
	removed, err := s.store.RetainImages(ctx, org, now.Add(-keepFor), keep)
	if err != nil {
		s.log.Error("retention: images", "err", err)
		return
	}
	s.removeImageFiles(org, removed)
	if len(removed) > 0 {
		s.log.Info("retention: removed old images", "images", len(removed))
	}
}

// imagesUsage is the disk the stored images take.
func (s *Server) imagesUsage() (int64, error) {
	var total int64
	err := filepath.WalkDir(s.imagesDir(), func(_ string, d fs.DirEntry, err error) error {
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
