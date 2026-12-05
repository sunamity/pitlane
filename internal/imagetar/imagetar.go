// Package imagetar checks docker-save tars before anyone trusts them: the server when a machine
// uploads one, and the agent before it hands one to `docker load`. A tar passes only if it is a
// plain docker-save tar of exactly one image with exactly one name, so loading it can add that
// one tag and move no other, and it says which image (its IDs) it holds.
package imagetar

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxMeta caps the JSON files of a tar that are read.
const maxMeta = 1 << 20

// Info is what a checked tar holds.
type Info struct {
	// IDs are the image's identities: the config digest (the image ID of Docker's own image
	// store) and the digests of the manifests the OCI index lists (the ID with the containerd
	// image store), each "sha256:<hex>".
	IDs []string
	// Size is the sum of the entries' sizes: what extracting the tar writes.
	Size int64
}

// Check reads a docker-save tar to its end and checks it:
//   - every entry is a directory, a regular file or a symlink, at a clean relative path, named
//     once, and not below a symlink;
//   - a symlink's target stays inside the tar (relative, never above its root);
//   - the entries' sizes add up to at most maxSize (0: no limit);
//   - manifest.json describes exactly one image, tagged exactly tag, and every other name the
//     tar carries (the OCI index's names, the legacy repositories file) is tag too. With tag ""
//     only one image is required, whatever its name (a release's base image tar, already
//     verified against the release signature).
func Check(r io.Reader, tag string, maxSize int64) (Info, error) {
	tr := tar.NewReader(r)
	meta := map[string][]byte{}
	seen := map[string]bool{}
	links := map[string]bool{} // symlinks, by clean name
	var info Info
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return info, fmt.Errorf("not a tar: %w", err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "" || name == "." {
			continue // the root itself
		}
		if !filepath.IsLocal(name) || path.Clean(name) != name || strings.Contains(name, `\`) {
			return info, fmt.Errorf("entry %q is not a clean relative path", h.Name)
		}
		if seen[name] {
			return info, fmt.Errorf("entry %q appears twice", h.Name)
		}
		seen[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if links[dir] {
				return info, fmt.Errorf("entry %q lies below the symlink %q", h.Name, dir)
			}
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg:
		case tar.TypeSymlink:
			target := path.Join(path.Dir(name), h.Linkname)
			if path.IsAbs(h.Linkname) || !filepath.IsLocal(target) {
				return info, fmt.Errorf("symlink %q points outside the tar (%q)", h.Name, h.Linkname)
			}
			links[name] = true
		default:
			return info, fmt.Errorf("entry %q has type %q; a docker-save tar has only directories, files and symlinks", h.Name, h.Typeflag)
		}
		info.Size += h.Size
		if maxSize > 0 && info.Size > maxSize {
			return info, fmt.Errorf("its contents are larger than %d bytes", maxSize)
		}
		switch name {
		case "manifest.json", "index.json", "repositories":
			b, err := io.ReadAll(io.LimitReader(tr, maxMeta+1))
			if err != nil {
				return info, err
			}
			if len(b) > maxMeta {
				return info, fmt.Errorf("%s is over %d bytes", name, maxMeta)
			}
			meta[name] = b
		}
	}
	// The end-of-archive blocks may be followed by padding: read it, so a caller teeing the
	// stream stores all of it.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return info, err
	}
	ids, err := checkNames(meta, tag)
	info.IDs = ids
	return info, err
}

func checkNames(meta map[string][]byte, tag string) ([]string, error) {
	b, ok := meta["manifest.json"]
	if !ok {
		return nil, errors.New("no manifest.json: not a docker-save tar")
	}
	var manifest []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if len(manifest) != 1 || (tag != "" && !slices.Equal(manifest[0].RepoTags, []string{tag})) {
		var got []string
		for _, m := range manifest {
			got = append(got, m.RepoTags...)
		}
		return nil, fmt.Errorf("it must hold exactly one image tagged %s; manifest.json has %d image(s) tagged %v", tag, len(manifest), got)
	}
	var ids []string
	// "blobs/sha256/<hex>" (OCI layout) or "<hex>.json" (the legacy layout).
	cfg := strings.TrimSuffix(path.Base(manifest[0].Config), ".json")
	if isHex64(cfg) {
		ids = append(ids, "sha256:"+cfg)
	}
	repo, ref := splitTag(tag)
	if b, ok := meta["index.json"]; ok {
		var index struct {
			Manifests []struct {
				Digest      string            `json:"digest"`
				Annotations map[string]string `json:"annotations"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(b, &index); err != nil {
			return nil, fmt.Errorf("index.json: %w", err)
		}
		for _, m := range index.Manifests {
			if tag != "" {
				if n, ok := m.Annotations["io.containerd.image.name"]; ok && familiar(n) != familiar(tag) {
					return nil, fmt.Errorf("index.json names image %q, want %s", n, tag)
				}
				if n, ok := m.Annotations["org.opencontainers.image.ref.name"]; ok && n != ref && n != tag {
					return nil, fmt.Errorf("index.json names reference %q, want %s", n, ref)
				}
			}
			if d, ok := strings.CutPrefix(m.Digest, "sha256:"); ok && isHex64(d) {
				ids = append(ids, m.Digest)
			}
		}
	}
	if b, ok := meta["repositories"]; ok && tag != "" {
		var repos map[string]map[string]string
		if err := json.Unmarshal(b, &repos); err != nil {
			return nil, fmt.Errorf("repositories: %w", err)
		}
		for r, tags := range repos {
			for t := range tags {
				if r != repo || t != ref {
					return nil, fmt.Errorf("repositories names %s:%s, want %s", r, t, tag)
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("manifest.json names no image config")
	}
	return ids, nil
}

// familiar strips Docker Hub's implied prefixes (docker.io/library/x is x), the form names take
// in an OCI index written by buildx.
func familiar(name string) string {
	for _, p := range []string{"docker.io/library/", "docker.io/", "index.docker.io/library/", "index.docker.io/"} {
		if rest, ok := strings.CutPrefix(name, p); ok {
			return rest
		}
	}
	return name
}

// splitTag splits repo:tag at the last colon after the last slash.
func splitTag(tag string) (repo, ref string) {
	slash := strings.LastIndex(tag, "/")
	if i := strings.LastIndex(tag, ":"); i > slash {
		return tag[:i], tag[i+1:]
	}
	return tag, "latest"
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Matches reports whether id (an image ID the runtime reports) is one of the IDs.
func (i Info) Matches(id string) bool { return slices.Contains(i.IDs, id) }
