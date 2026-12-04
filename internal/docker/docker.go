// Package docker is a minimal Docker Engine API client over the local socket. It covers exactly what
// the machine agent needs (images, containers, logs, networks, volumes) and has no dependency on the
// Docker SDK, so the agent stays a small static binary that works with any runtime exposing the
// Engine API (Docker Engine, Docker Desktop, OrbStack).
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client talks to one Docker daemon.
type Client struct {
	host    string // as resolved: unix:///path or tcp://host:port
	base    string // http base URL
	version string // API version prefix, e.g. "v1.52" (set by Ping)
	hc      *http.Client
}

// Error is a non-2xx answer from the daemon.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker: %d: %s", e.Status, e.Message) }

// IsNotFound reports whether err is a 404 from the daemon.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// IsConflict reports whether err is a 409 from the daemon (e.g. name in use, volume in use).
func IsConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

// DiscoverHost returns the daemon address to use: explicit (config), then $DOCKER_HOST, then the
// first existing well-known socket (OrbStack, Docker Desktop, the system socket).
func DiscoverHost(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		return h, nil
	}
	var cands []string
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands,
			filepath.Join(home, ".orbstack", "run", "docker.sock"),
			filepath.Join(home, ".docker", "run", "docker.sock"))
	}
	cands = append(cands, "/var/run/docker.sock")
	for _, p := range cands {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return "unix://" + p, nil
		}
	}
	return "", fmt.Errorf("no Docker socket found (tried %s); set docker_host or DOCKER_HOST", strings.Join(cands, ", "))
}

// New creates a client for host ("" = discover). Supported: unix:///path, tcp://host:port (no TLS).
func New(host string) (*Client, error) {
	host, err := DiscoverHost(host)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second}
	c := &Client{host: host}
	switch {
	case strings.HasPrefix(host, "unix://"):
		path := strings.TrimPrefix(host, "unix://")
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
		c.base = "http://docker"
	case strings.HasPrefix(host, "tcp://"):
		c.base = "http://" + strings.TrimPrefix(host, "tcp://")
	default:
		return nil, fmt.Errorf("unsupported docker host %q (want unix:// or tcp://)", host)
	}
	// No client timeout: log follow, wait and pulls are long; callers bound them with contexts.
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

// Host is the resolved daemon address (for DOCKER_HOST of a docker CLI fallback).
func (c *Client) Host() string { return c.host }

// Close releases idle connections.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// Ping checks the daemon and pins the API version it reports.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping %s: %w", c.host, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		return &Error{Status: resp.StatusCode, Message: "ping failed"}
	}
	if v := resp.Header.Get("Api-Version"); v != "" {
		c.version = "v" + v
	}
	return nil
}

func (c *Client) url(path string, q url.Values) string {
	u := c.base
	if c.version != "" {
		u += "/" + c.version
	}
	u += path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// do sends a request and returns the response for 2xx; otherwise it decodes the error body.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var m struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &m) == nil && m.Message != "" {
			msg = m.Message
		}
		return nil, &Error{Status: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

// call does a request and decodes a JSON answer into out (nil = discard).
func (c *Client) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := c.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func labelFilter(labels map[string]string) url.Values {
	var ls []string
	for k, v := range labels {
		ls = append(ls, k+"="+v)
	}
	f, _ := json.Marshal(map[string][]string{"label": ls})
	return url.Values{"filters": {string(f)}}
}

// ---- system ----

// Info is the subset of GET /info the agent uses.
type Info struct {
	Architecture  string `json:"Architecture"` // x86_64, aarch64
	OSType        string `json:"OSType"`
	NCPU          int    `json:"NCPU"`
	MemTotal      int64  `json:"MemTotal"`
	ServerVersion string `json:"ServerVersion"`
}

func (c *Client) Info(ctx context.Context) (Info, error) {
	var i Info
	err := c.call(ctx, "GET", "/info", nil, nil, &i)
	return i, err
}

// GoArch maps the daemon's architecture name to Go's (amd64, arm64, …).
func GoArch(dockerArch string) string {
	switch dockerArch {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "arm":
		return "arm"
	}
	return dockerArch
}

// ---- containers ----

// Mount is a volume or bind mount.
type Mount struct {
	Type     string `json:"Type"` // volume | bind
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

type HostConfig struct {
	Mounts      []Mount `json:"Mounts,omitempty"`
	NanoCPUs    int64   `json:"NanoCpus,omitempty"`
	Memory      int64   `json:"Memory,omitempty"`
	NetworkMode string  `json:"NetworkMode,omitempty"`
	Init        *bool   `json:"Init,omitempty"`
}

type EndpointSettings struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type NetworkingConfig struct {
	EndpointsConfig map[string]EndpointSettings `json:"EndpointsConfig,omitempty"`
}

// ContainerConfig is the body of POST /containers/create.
type ContainerConfig struct {
	Image      string            `json:"Image"`
	Cmd        []string          `json:"Cmd,omitempty"`
	Entrypoint []string          `json:"Entrypoint"` // nil = image default; empty = none
	Env        []string          `json:"Env,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	User       string            `json:"User,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	Tty        bool              `json:"Tty"`
	HostConfig HostConfig        `json:"HostConfig"`
	Networking *NetworkingConfig `json:"NetworkingConfig,omitempty"`
}

// ContainerCreate creates a container (name may be empty) and returns its id.
func (c *Client) ContainerCreate(ctx context.Context, name string, cfg ContainerConfig) (string, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, "POST", "/containers/create", q, cfg, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
}

// ContainerWait blocks until the container is not running and returns its exit code. Call it after
// start: on a created-but-never-started container it returns at once.
func (c *Client) ContainerWait(ctx context.Context, id string) (int, error) {
	var out struct {
		StatusCode int `json:"StatusCode"`
		Error      *struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	if err := c.call(ctx, "POST", "/containers/"+id+"/wait", url.Values{"condition": {"not-running"}}, nil, &out); err != nil {
		return -1, err
	}
	if out.Error != nil && out.Error.Message != "" {
		return out.StatusCode, fmt.Errorf("docker wait: %s", out.Error.Message)
	}
	return out.StatusCode, nil
}

// ContainerKill sends a signal (e.g. "KILL", "TERM"). A container that is not running is not an error.
func (c *Client) ContainerKill(ctx context.Context, id, signal string) error {
	err := c.call(ctx, "POST", "/containers/"+id+"/kill", url.Values{"signal": {signal}}, nil, nil)
	if IsConflict(err) || IsNotFound(err) {
		return nil
	}
	return err
}

// ContainerStop sends SIGTERM, then SIGKILL after grace.
func (c *Client) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	err := c.call(ctx, "POST", "/containers/"+id+"/stop", url.Values{"t": {fmt.Sprint(int(grace.Seconds()))}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// ContainerRemove force-removes a container and its anonymous volumes. Missing is not an error.
func (c *Client) ContainerRemove(ctx context.Context, id string) error {
	err := c.call(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	var e *Error
	if errors.As(err, &e) && strings.Contains(e.Message, "is already in progress") {
		return nil
	}
	return err
}

// Container is one entry of GET /containers/json.
type Container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

// ContainerList lists all containers (running or not) carrying every given label.
func (c *Client) ContainerList(ctx context.Context, labels map[string]string) ([]Container, error) {
	q := labelFilter(labels)
	q.Set("all", "1")
	var out []Container
	err := c.call(ctx, "GET", "/containers/json", q, nil, &out)
	return out, err
}

// ContainerLogs returns the container's stdout and stderr stream (multiplexed unless the container
// has a TTY; use Demux). follow keeps it open until the container exits.
func (c *Client) ContainerLogs(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if follow {
		q.Set("follow", "1")
	}
	resp, err := c.do(ctx, "GET", "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return nil, err
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "raw-stream") {
		return &rawStream{resp.Body}, nil
	}
	return resp.Body, nil
}

// rawStream marks a TTY (non-multiplexed) log stream so Demux copies it as is.
type rawStream struct{ io.ReadCloser }

// ---- images ----

// ImageInspect is the subset of GET /images/{name}/json the agent uses.
type ImageInspect struct {
	ID           string `json:"Id"`
	Architecture string `json:"Architecture"`
	Config       struct {
		User string `json:"User"`
	} `json:"Config"`
}

// ImageInspect returns the image, or an error satisfying IsNotFound.
func (c *Client) ImageInspect(ctx context.Context, ref string) (ImageInspect, error) {
	var out ImageInspect
	err := c.call(ctx, "GET", "/images/"+ref+"/json", nil, nil, &out)
	return out, err
}

// ImageRemove removes an image by reference (used by tests).
func (c *Client) ImageRemove(ctx context.Context, ref string) error {
	err := c.call(ctx, "DELETE", "/images/"+ref, url.Values{"force": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// ---- networks ----

type Network struct {
	ID     string            `json:"Id"`
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// NetworkCreate creates a bridge network and returns its id.
func (c *Client) NetworkCreate(ctx context.Context, name string, labels map[string]string) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.call(ctx, "POST", "/networks/create", nil, map[string]any{
		"Name": name, "Driver": "bridge", "Labels": labels,
	}, &out)
	return out.ID, err
}

func (c *Client) NetworkRemove(ctx context.Context, id string) error {
	err := c.call(ctx, "DELETE", "/networks/"+id, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) NetworkList(ctx context.Context, labels map[string]string) ([]Network, error) {
	var out []Network
	err := c.call(ctx, "GET", "/networks", labelFilter(labels), nil, &out)
	return out, err
}

// ---- volumes ----

type Volume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// VolumeCreate creates a named local volume. Creating one that exists returns the existing volume.
func (c *Client) VolumeCreate(ctx context.Context, name string, labels map[string]string) error {
	return c.call(ctx, "POST", "/volumes/create", nil, map[string]any{
		"Name": name, "Driver": "local", "Labels": labels,
	}, nil)
}

func (c *Client) VolumeRemove(ctx context.Context, name string) error {
	err := c.call(ctx, "DELETE", "/volumes/"+name, url.Values{"force": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) VolumeList(ctx context.Context, labels map[string]string) ([]Volume, error) {
	var out struct {
		Volumes []Volume `json:"Volumes"`
	}
	err := c.call(ctx, "GET", "/volumes", labelFilter(labels), nil, &out)
	return out.Volumes, err
}
