package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/scripts"
)

// started stands in for the embedded installer's modification time (If-Modified-Since).
var started = time.Now()

// installScript serves the embedded installer, so a machine that reaches the server needs nothing
// else: curl -fsSL <server>/install.sh | sh -s -- --server <server> --code <code>.
func (s *Server) installScript(c *call) (any, error) {
	c.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	c.w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(c.w, c.r, "install.sh", started, bytes.NewReader(scripts.Install))
	return written, nil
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
	f, err := os.Open(filepath.Join(s.opts.DownloadsDir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, missing
	}
	ctype := "application/octet-stream"
	if name == "SHA256SUMS" {
		ctype = "text/plain; charset=utf-8"
	}
	c.w.Header().Set("Content-Type", ctype)
	c.w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(c.w, c.r, name, st.ModTime(), f)
	return written, nil
}

// downloadsState reports which download files are missing from the downloads dir.
func (s *Server) downloadsState() (missing []string) {
	for _, name := range api.DownloadFiles {
		if st, err := os.Stat(filepath.Join(s.opts.DownloadsDir, name)); err != nil || !st.Mode().IsRegular() {
			missing = append(missing, name)
		}
	}
	return missing
}
