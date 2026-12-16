package server

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/scripts"
)

// started stands in for the embedded installer's modification time (If-Modified-Since).
var started = time.Now()

// installScript serves the installer, so a machine that reaches the server needs nothing else:
// curl -fsSL <server>/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- --server <server>. The release's copy
// that `pitlane release fetch` put into the downloads dir matches the binaries there; without
// it, the installer embedded in this binary.
func (s *Server) installScript(c *call) (any, error) {
	c.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	c.w.Header().Set("Cache-Control", "no-cache")
	f, st, err := s.openDownload("install.sh")
	if err != nil {
		http.ServeContent(c.w, c.r, "install.sh", started, bytes.NewReader(scripts.Install))
		return written, nil
	}
	defer f.Close()
	http.ServeContent(c.w, c.r, "install.sh", st.ModTime(), f)
	return written, nil
}

// openDownload opens a regular file of the downloads dir.
func (s *Server) openDownload(name string) (*os.File, os.FileInfo, error) {
	return openRegular(filepath.Join(s.opts.DownloadsDir, name))
}

// openRegular opens a regular file (a symlink to one counts).
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fs.ErrNotExist
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// downloadsGet serves one release file from the downloads dir. Only the exact names in
// api.DownloadFiles are served, so no other file of the data dir can be reached; there is no
// listing.
func (s *Server) downloadsGet(c *call) (any, error) {
	name := c.r.PathValue("file")
	if !slices.Contains(api.DownloadFiles, name) {
		return nil, api.E(api.CodeNotFound, "GET /dl/SHA256SUMS lists the files", "no download %q", name)
	}
	missing := api.E(api.CodeNotFound, "on the server: pitlane release fetch (or copy the release files into "+s.opts.DownloadsDir+")",
		"the server has no %s in its downloads dir", name)
	f, st, err := s.openDownload(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	serveDownload(c, name, f, st)
	return written, nil
}

// downloadsGetRelease serves a file of a release the downloads dir keeps (downloads_dir/<version>/,
// or the current release's files when version is the current one), by the names of
// downloadsGet: an agent on an earlier release gets its own base image during a rollout.
func (s *Server) downloadsGetRelease(c *call) (any, error) {
	version, name := c.r.PathValue("version"), c.r.PathValue("file")
	if !api.IsReleaseVersion(version) || !slices.Contains(api.DownloadFiles, name) {
		return nil, api.E(api.CodeNotFound, "GET /dl/SHA256SUMS lists the files", "no download %q of %q", name, version)
	}
	f, st, err := s.openRelease(version, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, api.E(api.CodeNotFound, "upgrade the machine to the server's release, or on the server: pitlane release fetch --version "+version,
			"the server keeps no %s of release %s (it serves %s)", name, version, cmp.Or(s.downloadsVersion(), "no release"))
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	serveDownload(c, name, f, st)
	return written, nil
}

// openRelease opens a file of a release the downloads dir keeps: downloads_dir/<version>/<name>,
// else the current release's own file when version may be the current one (current releases).
func (s *Server) openRelease(version, name string) (*os.File, os.FileInfo, error) {
	f, st, err := openRegular(filepath.Join(s.opts.DownloadsDir, version, name))
	if errors.Is(err, fs.ErrNotExist) && s.currentRelease(version) {
		return s.openDownload(name)
	}
	return f, st, err
}

// currentRelease reports whether the files in the downloads dir itself may be those of version:
// VERSION says so, or there is no VERSION (files copied in by hand, as release fetch before
// kept releases left them too). The signed checksums and the tag inside a base image tar still
// tell the agent whether it got its own release.
func (s *Server) currentRelease(version string) bool {
	cur := s.downloadsVersion()
	return cur == "" || cur == version
}

// releaseFile is the path of a file of a kept release (as openRelease finds it), "" when it
// has none.
func (s *Server) releaseFile(version, name string) string {
	paths := []string{filepath.Join(s.opts.DownloadsDir, version, name)}
	if s.currentRelease(version) {
		paths = append(paths, filepath.Join(s.opts.DownloadsDir, name))
	}
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// downloadsVersion is the version of the current release files (VERSION), "" when unknown.
// Unlike releaseVersion it may be newer than the server.
func (s *Server) downloadsVersion() string {
	if s.opts.DownloadsDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.opts.DownloadsDir, api.VersionFile))
	if err != nil {
		return ""
	}
	if v := strings.TrimSpace(string(b)); api.IsReleaseVersion(v) {
		return v
	}
	return ""
}

func serveDownload(c *call, name string, f *os.File, st os.FileInfo) {
	ctype := "application/octet-stream"
	switch {
	case name == "SHA256SUMS" || name == "SHA256SUMS.sig" || name == "install.sh":
		ctype = "text/plain; charset=utf-8"
	case strings.HasSuffix(name, ".tar"):
		ctype = "application/x-tar" // a base image (docker save) machines load
	case strings.HasSuffix(name, ".zip"):
		ctype = "application/zip" // the macOS app
	}
	c.w.Header().Set("Content-Type", ctype)
	c.w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(c.w, c.r, name, st.ModTime(), f)
}

// downloadsState reports which download files are missing from the downloads dir. An optional
// file (api.OptionalDownload: older releases have none) is not counted.
func (s *Server) downloadsState() (missing []string) {
	for _, name := range api.DownloadFiles {
		if api.OptionalDownload(name) {
			continue
		}
		if st, err := os.Stat(filepath.Join(s.opts.DownloadsDir, name)); err != nil || !st.Mode().IsRegular() {
			missing = append(missing, name)
		}
	}
	return missing
}
