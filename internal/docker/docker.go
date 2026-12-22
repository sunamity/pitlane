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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client talks to one Docker daemon.
type Client struct {
	host string // as resolved: unix:///path or tcp://host:port
	base string // http base URL
	hc   *http.Client
	// version is the API version prefix, e.g. "v1.52", set by Ping: the agent pings from its
	// lease poll and its host reports at once, while jobs make calls.
	mu      sync.Mutex
	version string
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
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		// Docker Desktop answers 503 with why while its VM does not start.
		msg := strings.TrimSpace(string(body))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		if msg == "" || msg == "OK" {
			msg = "ping failed"
		}
		return &Error{Status: resp.StatusCode, Message: msg}
	}
	if v := resp.Header.Get("Api-Version"); v != "" {
		c.mu.Lock()
		c.version = "v" + v
		c.mu.Unlock()
	}
	return nil
}

func (c *Client) url(path string, q url.Values) string {
	u := c.base
	c.mu.Lock()
	v := c.version
	c.mu.Unlock()
	if v != "" {
		u += "/" + v
	}
	u += path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// do sends a request and returns the response for 2xx; otherwise it decodes the error body.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	if body == nil {
		return c.doRaw(ctx, method, path, q, nil, "")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.doRaw(ctx, method, path, q, bytes.NewReader(b), "application/json")
}

// doRaw is do with a raw body of content type ctype (a tar, streamed).
func (c *Client) doRaw(ctx context.Context, method, path string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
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

// Labels every Pitlane-owned object carries; a Selector requires both.
const (
	LabelAgent   = "dev.pitlane.agent"   // the machine agent's name
	LabelInstall = "dev.pitlane.install" // the agent install's random id (agent config install_id)
)

// Selector is a label filter that can only name objects Pitlane created: it always includes a
// non-empty LabelAgent and LabelInstall. Every list and remove call takes one, and a remove first
// checks the object's labels, so this client cannot list or delete anything else, whatever id or
// name it is given (docs/architecture.md §8).
type Selector struct{ labels map[string]string }

// ErrNotOwned is returned by a remove call whose object does not carry the selector's labels.
var ErrNotOwned = errors.New("docker: refusing to remove an object without the Pitlane labels of this agent")

// Select builds a Selector from labels, which must include non-empty LabelAgent and LabelInstall.
func Select(labels map[string]string) (Selector, error) {
	if labels[LabelAgent] == "" || labels[LabelInstall] == "" {
		return Selector{}, fmt.Errorf("docker: a selector needs %s and %s labels (got %v)", LabelAgent, LabelInstall, labels)
	}
	m := make(map[string]string, len(labels))
	for k, v := range labels {
		m[k] = v
	}
	return Selector{labels: m}, nil
}

// With returns a narrower selector that also requires k=v.
func (s Selector) With(k, v string) Selector {
	m := make(map[string]string, len(s.labels)+1)
	for kk, vv := range s.labels {
		m[kk] = vv
	}
	m[k] = v
	return Selector{labels: m}
}

// Labels returns a copy of the selector's labels.
func (s Selector) Labels() map[string]string {
	m := make(map[string]string, len(s.labels))
	for k, v := range s.labels {
		m[k] = v
	}
	return m
}

func (s Selector) valid() bool { return s.labels[LabelAgent] != "" && s.labels[LabelInstall] != "" }

// Matches reports whether an object's labels carry every label of the selector.
func (s Selector) Matches(labels map[string]string) bool {
	if !s.valid() {
		return false
	}
	for k, v := range s.labels {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func (s Selector) filter() (url.Values, error) {
	if !s.valid() {
		return nil, ErrNotOwned
	}
	var ls []string
	for k, v := range s.labels {
		ls = append(ls, k+"="+v)
	}
	f, _ := json.Marshal(map[string][]string{"label": ls})
	return url.Values{"filters": {string(f)}}, nil
}

// owned inspects an object (GET path) and reports whether it exists and carries sel's labels.
func (c *Client) owned(ctx context.Context, sel Selector, path string, labels func(body []byte) map[string]string) (bool, error) {
	if !sel.valid() {
		return false, ErrNotOwned
	}
	resp, err := c.do(ctx, "GET", path, nil, nil)
	if IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return false, err
	}
	if !sel.Matches(labels(b)) {
		return false, ErrNotOwned
	}
	return true, nil
}

func configLabels(b []byte) map[string]string {
	var v struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	json.Unmarshal(b, &v)
	return v.Config.Labels
}

func topLabels(b []byte) map[string]string {
	var v struct {
		Labels map[string]string `json:"Labels"`
	}
	json.Unmarshal(b, &v)
	return v.Labels
}

// ---- system ----

// Info is the subset of GET /info the agent uses.
type Info struct {
	Architecture  string `json:"Architecture"` // x86_64, aarch64
	OSType        string `json:"OSType"`
	NCPU          int    `json:"NCPU"`
	MemTotal      int64  `json:"MemTotal"`
	ServerVersion string `json:"ServerVersion"`
	DockerRootDir string `json:"DockerRootDir"` // the engine's data root, on the engine's host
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
	Mounts   []Mount `json:"Mounts,omitempty"`
	NanoCPUs int64   `json:"NanoCpus,omitempty"`
	Memory   int64   `json:"Memory,omitempty"`
	// MemoryReservation is a soft limit: under memory pressure the kernel reclaims from
	// containers above it first. At most Memory.
	MemoryReservation int64 `json:"MemoryReservation,omitempty"`
	// MemorySwap is memory plus swap; equal to Memory means no swap. Unset, Docker allows swap
	// up to Memory again, so a container over its limit pages out instead of being killed.
	MemorySwap  int64  `json:"MemorySwap,omitempty"`
	NetworkMode string `json:"NetworkMode,omitempty"`
	Init        *bool  `json:"Init,omitempty"`
	PidsLimit   *int64 `json:"PidsLimit,omitempty"`
	// ReadonlyRootfs mounts the container's root file system read-only.
	ReadonlyRootfs bool     `json:"ReadonlyRootfs,omitempty"`
	CapDrop        []string `json:"CapDrop,omitempty"`
	CapAdd         []string `json:"CapAdd,omitempty"`
	SecurityOpt    []string `json:"SecurityOpt,omitempty"`
	// CgroupParent places the container's cgroup under this one: a slice such as pitlane.slice
	// with the systemd cgroup driver, a path under the cgroup root with cgroupfs.
	CgroupParent string `json:"CgroupParent,omitempty"`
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

// Stats is the subset of GET /containers/{id}/stats the agent uses.
type Stats struct {
	Read     time.Time `json:"read"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"` // ns of CPU time since the container started
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// Memory is the container's working set: usage minus inactive file cache, as `docker stats`
// shows it (cgroup v2 inactive_file, v1 total_inactive_file).
func (s Stats) Memory() int64 {
	cache, ok := s.MemoryStats.Stats["inactive_file"]
	if !ok {
		cache = s.MemoryStats.Stats["total_inactive_file"]
	}
	if cache > s.MemoryStats.Usage {
		return 0
	}
	return int64(s.MemoryStats.Usage - cache)
}

// ContainerStats reads one stats sample without waiting for a second one (one-shot); CPU use
// is the difference between two samples' TotalUsage.
func (c *Client) ContainerStats(ctx context.Context, id string) (Stats, error) {
	var st Stats
	err := c.call(ctx, "GET", "/containers/"+id+"/stats", url.Values{"stream": {"false"}, "one-shot": {"true"}}, nil, &st)
	return st, err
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

// ContainerState is the part of a container's inspect the agent reads.
type ContainerState struct {
	Running   bool `json:"Running"`
	OOMKilled bool `json:"OOMKilled"` // the kernel killed a process of it for memory (its cgroup's limit)
	ExitCode  int  `json:"ExitCode"`
}

// ContainerInspectState reads a container's state (GET /containers/{id}/json).
func (c *Client) ContainerInspectState(ctx context.Context, id string) (ContainerState, error) {
	var out struct {
		State ContainerState `json:"State"`
	}
	err := c.call(ctx, "GET", "/containers/"+url.PathEscape(id)+"/json", nil, nil, &out)
	return out.State, err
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

// ContainerRemove force-removes a container and its anonymous volumes, only if it carries sel's
// labels (ErrNotOwned otherwise). Missing is not an error.
func (c *Client) ContainerRemove(ctx context.Context, sel Selector, id string) error {
	ok, err := c.owned(ctx, sel, "/containers/"+url.PathEscape(id)+"/json", configLabels)
	if err != nil || !ok {
		return err
	}
	err = c.call(ctx, "DELETE", "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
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

// ContainerList lists all containers (running or not) carrying every label of sel.
func (c *Client) ContainerList(ctx context.Context, sel Selector) ([]Container, error) {
	q, err := sel.filter()
	if err != nil {
		return nil, err
	}
	q.Set("all", "1")
	var out []Container
	if err := c.call(ctx, "GET", "/containers/json", q, nil, &out); err != nil {
		return nil, err
	}
	return keep(out, sel, func(x Container) map[string]string { return x.Labels }), nil
}

// keep drops list entries without sel's labels (the daemon filtered already; this is a guard).
func keep[T any](xs []T, sel Selector, labels func(T) map[string]string) []T {
	out := xs[:0]
	for _, x := range xs {
		if sel.Matches(labels(x)) {
			out = append(out, x)
		}
	}
	return out
}

// ContainerLogs returns the container's stdout and stderr stream (multiplexed unless the container
// has a TTY; use Demux). follow keeps it open until the container exits.
func (c *Client) ContainerLogs(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
	q := url.Values{}
	if follow {
		q.Set("follow", "1")
	}
	return c.logs(ctx, id, q)
}

// ContainerLogTail returns the last lines of the container's stdout and stderr (not followed;
// multiplexed unless the container has a TTY; use Demux).
func (c *Client) ContainerLogTail(ctx context.Context, id string, lines int) (io.ReadCloser, error) {
	return c.logs(ctx, id, url.Values{"tail": {strconv.Itoa(lines)}})
}

// logs is GET /containers/{id}/logs of stdout and stderr with the extra query q.
func (c *Client) logs(ctx context.Context, id string, q url.Values) (io.ReadCloser, error) {
	q.Set("stdout", "1")
	q.Set("stderr", "1")
	resp, err := c.do(ctx, "GET", "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return nil, err
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "raw-stream") {
		return &rawStream{resp.Body}, nil
	}
	return resp.Body, nil
}

// ContainerExec runs cmd in a running container that carries sel's labels (ErrNotOwned
// otherwise) and waits until it exits; it returns the exit code. With out nil the exec runs
// detached and its output is discarded; otherwise its stdout and stderr are copied to out. When
// ctx ends first, it returns ctx's error and the process may keep running in the container (the
// Engine API cannot kill an exec); it ends with the container.
func (c *Client) ContainerExec(ctx context.Context, sel Selector, id string, cmd []string, out io.Writer) (int, error) {
	ok, err := c.owned(ctx, sel, "/containers/"+url.PathEscape(id)+"/json", configLabels)
	if err != nil {
		return -1, err
	}
	if !ok {
		return -1, &Error{Status: 404, Message: "no such container: " + id}
	}
	attach := out != nil
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, "POST", "/containers/"+url.PathEscape(id)+"/exec", nil,
		map[string]any{"Cmd": cmd, "AttachStdout": attach, "AttachStderr": attach}, &created); err != nil {
		return -1, err
	}
	start := map[string]any{"Detach": !attach, "Tty": false}
	if !attach {
		if err := c.call(ctx, "POST", "/exec/"+created.ID+"/start", nil, start, nil); err != nil {
			return -1, err
		}
	} else {
		// The daemon streams the output (multiplexed: no TTY) until the process exits.
		resp, err := c.do(ctx, "POST", "/exec/"+created.ID+"/start", nil, start)
		if err != nil {
			return -1, err
		}
		err = Demux(resp.Body, out, out)
		resp.Body.Close()
		if err != nil && ctx.Err() != nil {
			return -1, ctx.Err()
		}
	}
	for {
		var st struct {
			Running  bool `json:"Running"`
			ExitCode *int `json:"ExitCode"`
		}
		if err := c.call(ctx, "GET", "/exec/"+created.ID+"/json", nil, nil, &st); err != nil {
			return -1, err
		}
		if !st.Running && st.ExitCode != nil {
			return *st.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// rawStream marks a TTY (non-multiplexed) log stream so Demux copies it as is.
type rawStream struct{ io.ReadCloser }

// ---- images ----

// ImageInspect is the subset of GET /images/{name}/json the agent uses.
type ImageInspect struct {
	ID           string   `json:"Id"`
	RepoDigests  []string `json:"RepoDigests"`
	Architecture string   `json:"Architecture"`
	Config       struct {
		User string `json:"User"`
	} `json:"Config"`
}

// ImageInspect returns the image, or an error satisfying IsNotFound.
func (c *Client) ImageInspect(ctx context.Context, ref string) (ImageInspect, error) {
	var out ImageInspect
	err := c.call(ctx, "GET", imagePath(ref)+"/json", nil, nil, &out)
	return out, err
}

// ImageRemove removes an image by reference, only if it carries sel's labels (used by tests;
// the agent never removes images).
func (c *Client) ImageRemove(ctx context.Context, sel Selector, ref string) error {
	ok, err := c.owned(ctx, sel, imagePath(ref)+"/json", configLabels)
	if err != nil || !ok {
		return err
	}
	err = c.call(ctx, "DELETE", imagePath(ref), url.Values{"force": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// OwnedImagePrefix is the namespace of the images Pitlane builds and loads (api.ImageRegistry):
// a tag in it is Pitlane's by its name, whichever machine's labels the image carries (a loaded
// image carries its builder's).
const OwnedImagePrefix = "pitlane.local/"

// ownedTag reports whether ref is a tag in Pitlane's own namespace (and sel a valid selector).
func ownedTag(sel Selector, ref string) bool {
	return sel.valid() && strings.HasPrefix(ref, OwnedImagePrefix) && !strings.ContainsAny(ref, "@ ")
}

// ImageUntag removes the tag ref, which must lie in Pitlane's namespace (ErrNotOwned
// otherwise), and the image when no other tag or container holds it. Missing is not an error.
func (c *Client) ImageUntag(ctx context.Context, sel Selector, ref string) error {
	if !ownedTag(sel, ref) {
		return ErrNotOwned
	}
	err := c.call(ctx, "DELETE", imagePath(ref), url.Values{"noprune": {"0"}}, nil, nil)
	if IsNotFound(err) || IsConflict(err) { // in use by a container: it stays, untagged later
		return nil
	}
	return err
}

// OwnedImageTags lists the tags in Pitlane's namespace (OwnedImagePrefix) of the images that
// carry the label of a Pitlane build (labelKey, e.g. dev.pitlane.image), whoever built them.
func (c *Client) OwnedImageTags(ctx context.Context, labelKey string) ([]string, error) {
	f, _ := json.Marshal(map[string][]string{"label": {labelKey}})
	var out []struct {
		RepoTags []string `json:"RepoTags"`
	}
	if err := c.call(ctx, "GET", "/images/json", url.Values{"filters": {string(f)}}, nil, &out); err != nil {
		return nil, err
	}
	var tags []string
	for _, im := range out {
		for _, t := range im.RepoTags {
			if strings.HasPrefix(t, OwnedImagePrefix) {
				tags = append(tags, t)
			}
		}
	}
	return tags, nil
}

// BaseUntag removes the tag ref of an older release's base image (pitlane-base:<release>, as
// ImageRefs spells it; ErrNotOwned for any other ref, or an invalid sel), and the image when
// nothing else holds it: no other tag, child image or container. Missing or in use is not an
// error: it stays.
func (c *Client) BaseUntag(ctx context.Context, sel Selector, ref string) error {
	if !ownedBase(sel, ref) {
		return ErrNotOwned
	}
	err := c.call(ctx, "DELETE", imagePath(ref), url.Values{"noprune": {"0"}}, nil, nil)
	if IsNotFound(err) || IsConflict(err) {
		return nil
	}
	return err
}

// ownedBase reports whether ref is a versioned tag of Pitlane's base image, pitlane-base (also
// as Podman or Docker Hub spell it), not latest (and sel a valid selector).
func ownedBase(sel Selector, ref string) bool {
	name, tag := SplitRef(ref)
	switch name {
	case "pitlane-base", "localhost/pitlane-base", "docker.io/library/pitlane-base":
	default:
		return false
	}
	return sel.valid() && tag != "latest" && !strings.ContainsAny(ref, "@ ")
}

// ImageRefs lists the tags of repository repo on the runtime, newest image first. A tag counts
// as repo's when its name is repo, also as Podman (localhost/) or Docker Hub spell it.
func (c *Client) ImageRefs(ctx context.Context, repo string) ([]string, error) {
	var out []struct {
		RepoTags []string `json:"RepoTags"`
		Created  int64    `json:"Created"`
	}
	if err := c.call(ctx, "GET", "/images/json", nil, nil, &out); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	var refs []string
	for _, im := range out {
		for _, t := range im.RepoTags {
			name, _ := SplitRef(t)
			if name == repo || name == "localhost/"+repo || name == "docker.io/library/"+repo {
				refs = append(refs, t)
			}
		}
	}
	return refs, nil
}

// imagePath is /images/<ref> with each path segment of ref escaped (the daemon's route takes the
// slashes of a repository name as they are).
func imagePath(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/images/" + strings.Join(parts, "/")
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

// NetworkRemove removes a network, only if it carries sel's labels. Missing is not an error.
func (c *Client) NetworkRemove(ctx context.Context, sel Selector, id string) error {
	ok, err := c.owned(ctx, sel, "/networks/"+url.PathEscape(id), topLabels)
	if err != nil || !ok {
		return err
	}
	err = c.call(ctx, "DELETE", "/networks/"+url.PathEscape(id), nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// NetworkList lists the networks carrying every label of sel.
func (c *Client) NetworkList(ctx context.Context, sel Selector) ([]Network, error) {
	q, err := sel.filter()
	if err != nil {
		return nil, err
	}
	var out []Network
	if err := c.call(ctx, "GET", "/networks", q, nil, &out); err != nil {
		return nil, err
	}
	return keep(out, sel, func(x Network) map[string]string { return x.Labels }), nil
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

// VolumeRemove removes a volume, only if it carries sel's labels. Missing is not an error.
func (c *Client) VolumeRemove(ctx context.Context, sel Selector, name string) error {
	ok, err := c.owned(ctx, sel, "/volumes/"+url.PathEscape(name), topLabels)
	if err != nil || !ok {
		return err
	}
	err = c.call(ctx, "DELETE", "/volumes/"+url.PathEscape(name), url.Values{"force": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// VolumeList lists the volumes carrying every label of sel.
func (c *Client) VolumeList(ctx context.Context, sel Selector) ([]Volume, error) {
	q, err := sel.filter()
	if err != nil {
		return nil, err
	}
	var out struct {
		Volumes []Volume `json:"Volumes"`
	}
	if err := c.call(ctx, "GET", "/volumes", q, nil, &out); err != nil {
		return nil, err
	}
	return keep(out.Volumes, sel, func(x Volume) map[string]string { return x.Labels }), nil
}
