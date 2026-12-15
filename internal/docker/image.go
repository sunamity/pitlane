package docker

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// SplitRef splits an image reference into the name and the tag (or digest) for POST /images/create.
// A reference with neither gets tag "latest" (without a tag the API would pull every tag).
func SplitRef(ref string) (name, tag string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// ImageExists reports whether the image is present locally.
func (c *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, err := c.ImageInspect(ctx, ref)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// ImagePull pulls an image through the API (anonymous). Progress lines go to progress (may be nil).
// The API answers 200 and reports failures inside the JSON stream, so the stream is read to the end.
func (c *Client) ImagePull(ctx context.Context, ref string, progress io.Writer) error {
	name, tag := SplitRef(ref)
	resp, err := c.do(ctx, "POST", "/images/create", url.Values{"fromImage": {name}, "tag": {tag}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// The daemon answers 200 and reports a failure inside the stream (an *Error).
	return readStream(resp.Body, nil, func(m streamLine) {
		// Only whole-image status lines; per-layer progress would flood the job log.
		if progress != nil && m.ID == "" && m.Status != "" {
			fmt.Fprintln(progress, m.Status)
		}
	})
}

// DistributionInspect asks the registry, through the daemon, for the image's manifest without
// pulling anything (GET /distribution/{ref}/json). No credentials are sent, so it checks
// anonymous access.
func (c *Client) DistributionInspect(ctx context.Context, ref string) error {
	return c.call(ctx, "GET", "/distribution/"+ref+"/json", nil, nil, nil)
}

// IsMissingImage reports whether a pull failed because the image is not there for the
// caller: no such repository or tag, an invalid reference, or no access to it. The image's
// fault, not the daemon's.
func IsMissingImage(err error) bool {
	if err == nil {
		return false
	}
	if IsNotFound(err) || IsAuthError(err) {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, k := range []string{"manifest unknown", "repository does not exist", "invalid reference format", "manifest for", "not found: manifest"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// IsAuthError reports whether a pull failed for lack of credentials (or access to a private image).
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, k := range []string{"denied", "unauthorized", "authentication required", "no basic auth", "requires 'docker login'", "may require"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// EnsureImage pulls ref unless it is present. If the anonymous API pull is refused for lack of
// credentials, it runs `docker pull` so the user's credential helpers (docker login, keychains) apply.
// pulled reports whether a pull happened.
func (c *Client) EnsureImage(ctx context.Context, ref string, progress io.Writer) (pulled bool, err error) {
	ok, err := c.ImageExists(ctx, ref)
	if err != nil {
		return false, err
	}
	if ok {
		return false, nil
	}
	err = c.ImagePull(ctx, ref, progress)
	if err == nil || !IsAuthError(err) {
		return err == nil, err
	}
	cli := dockerCLI()
	if cli == "" {
		return false, fmt.Errorf("%w (and no docker CLI found to pull with stored credentials)", err)
	}
	if progress != nil {
		fmt.Fprintf(progress, "anonymous pull refused; retrying with %s pull\n", cli)
	}
	cmd := exec.CommandContext(ctx, cli, "pull", ref)
	cmd.Env = append(os.Environ(), "DOCKER_HOST="+c.host)
	out, cerr := cmd.CombinedOutput()
	if cerr != nil {
		return false, fmt.Errorf("docker pull %s: %v: %s", ref, cerr, strings.TrimSpace(lastLines(string(out), 5)))
	}
	return true, nil
}

func dockerCLI() string {
	if p, err := exec.LookPath("docker"); err == nil {
		return p
	}
	// launchd and systemd units often run with a minimal PATH.
	cands := []string{"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/usr/bin/docker"}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".orbstack", "bin", "docker"))
	}
	for _, p := range cands {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
