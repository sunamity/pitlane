package server

import (
	"bytes"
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
	f, err := os.Open(filepath.Join(s.opts.DownloadsDir, name))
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
	return written, nil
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
