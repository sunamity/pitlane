// Package ubicloud is the cloud connector for Ubicloud (https://www.ubicloud.com): workers are VMs
// in one project and location, in a private subnet whose firewall admits nothing inbound. A
// worker joins outbound over the server's public TLS listener, so it needs no open port.
//
// API: https://api.ubicloud.com with a personal access token as bearer token (openapi.yml in
// github.com/ubicloud/ubicloud). A VM takes a boot script (init_script, at most 2000 characters,
// run as root by cloud-init) and boots from a stock image or a machine image of the project
// (boot_image "<name>@<version>"), which Bake captures from a stopped VM.
package ubicloud

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
)

const (
	Kind             = "ubicloud"
	DefaultAPIURL    = "https://api.ubicloud.com"
	DefaultLocation  = "eu-central-h1" // Germany (Falkenstein)
	DefaultBootImage = "ubuntu-noble"
	DefaultImage     = "pitlane-worker"
	MaxScript        = 2000
	bakeSize         = "standard-2"
)

// gib is a gibibyte.
const gib = 1 << 30

// reserve is the memory a worker keeps for its OS, Docker and the agent.
const reserve = 2 * gib

// sizes are Ubicloud's standard x64 VMs with their list prices per hour in the German location
// (per minute x 60, https://www.ubicloud.com/docs/about/pricing, 2026-12-22), plus the public
// IPv4 address ($3.00/month, about $0.0041/hour).
var sizes = []struct {
	name   string
	cpus   float64
	memGiB int64
	perMin float64
}{
	{"standard-2", 2, 8, 0.00104},
	{"standard-4", 4, 16, 0.00208},
	{"standard-8", 8, 32, 0.00416},
	{"standard-16", 16, 64, 0.00831},
	{"standard-30", 30, 120, 0.01559},
	{"standard-60", 60, 240, 0.03117},
}

const ipv4PerHour = 3.00 / (30 * 24)

// Sizes are the sizes a worker can have: all vCPUs, the memory less what the OS keeps.
func Sizes() []cloud.Size {
	var out []cloud.Size
	for _, s := range sizes {
		out = append(out, cloud.Size{Name: s.name, CPUs: s.cpus, Mem: s.memGiB*gib - reserve, CostPerHour: s.perMin*60 + ipv4PerHour})
	}
	return out
}

func init() { cloud.Register(Kind, New, Sizes) }

// Conn is a connector to one Ubicloud project and location.
type Conn struct {
	api, token, project, location string
	bootImage, image              string
	bake                          bool
	prefix                        string
	http                          *http.Client
	pubKey                        string
	// Poll is how often Bake checks progress; tests shorten it.
	Poll time.Duration

	mu     sync.Mutex
	subnet string // the workers' private subnet id, once made
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// New makes a connector. The credential is a personal access token.
func New(cfg cloud.Config) (cloud.Provider, error) {
	u := cfg.Provider.Ubicloud
	if u == nil || u.ProjectID == "" {
		return nil, fmt.Errorf("ubicloud: project_id is required")
	}
	if cfg.Credential == "" {
		return nil, fmt.Errorf("ubicloud: no credential (a personal access token)")
	}
	c := &Conn{api: APIURL(*u), token: cfg.Credential, project: u.ProjectID,
		location: cmp.Or(u.Location, DefaultLocation), bootImage: cmp.Or(u.BootImage, DefaultBootImage),
		image: cmp.Or(u.MachineImage, DefaultImage), bake: u.Bake == nil || *u.Bake, prefix: cfg.Prefix, http: cfg.HTTP,
		Poll: 15 * time.Second}
	if err := checkAPIURL(c.api); err != nil {
		return nil, err
	}
	if !validName.MatchString(c.image) {
		return nil, fmt.Errorf("ubicloud: machine_image %q: want lowercase letters, digits and -", c.image)
	}
	if !validName.MatchString(c.prefix + "x") {
		return nil, fmt.Errorf("ubicloud: name prefix %q: want lowercase letters, digits and -", c.prefix)
	}
	// Ubicloud wants an SSH key per VM. Nobody holds this one's private half, so nobody can log
	// in; the firewall admits nothing inbound anyway.
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	c.pubKey = sshEd25519(pub)
	return c, nil
}

// APIURL is where a provider's requests go, and its token with them: api_url, else the default.
func APIURL(u api.UbicloudConfig) string {
	return strings.TrimRight(cmp.Or(u.APIURL, DefaultAPIURL), "/")
}

// checkAPIURL accepts https, and plain http only to this host (a test's fake): the token goes
// in every request.
func checkAPIURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("ubicloud: api_url %q is not a URL without credentials", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("ubicloud: api_url %q: want https (plain http only to localhost)", raw)
}

// sshEd25519 is pub in the authorized_keys format.
func sshEd25519(pub ed25519.PublicKey) string {
	var b bytes.Buffer
	for _, f := range [][]byte{[]byte("ssh-ed25519"), pub} {
		binary.Write(&b, binary.BigEndian, uint32(len(f)))
		b.Write(f)
	}
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(b.Bytes()) + " pitlane-worker"
}

// vm is the API's VM.
type vm struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
	Size  string `json:"size"`
}

func (v vm) worker() cloud.Worker {
	return cloud.Worker{ID: v.ID, Name: v.Name, Size: v.Size, State: state(v.State)}
}

// state maps Ubicloud's VM states to the connector's.
func state(s string) string {
	switch s {
	case "running":
		return cloud.StateRunning
	case "stopped":
		return cloud.StateStopped
	case "deleting", "destroying":
		return cloud.StateDeleting
	case "destroyed":
		return cloud.StateGone
	case "failed":
		return cloud.StateFailed
	}
	return cloud.StateStarting // creating, starting, waiting, ...
}

// Error is an error answer of the API.
type Error struct {
	Status  int
	Type    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("ubicloud: %d %s: %s", e.Status, e.Type, e.Message)
}

func (e *Error) Unwrap() error {
	switch {
	case e.Status == http.StatusNotFound:
		return cloud.ErrNotFound
	case e.Status >= 400 && e.Status < 500:
		return cloud.ErrRefused
	}
	return nil
}

func (c *Conn) path(format string, a ...any) string {
	for i, v := range a {
		a[i] = url.PathEscape(fmt.Sprint(v))
	}
	return fmt.Sprintf("/project/%s/location/%s", url.PathEscape(c.project), url.PathEscape(c.location)) + fmt.Sprintf(format, a...)
}

func (c *Conn) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// A transport error can quote the request (a redirect's URL, say): scrubbed of the token.
		return errors.New(cloud.Scrub(fmt.Sprintf("ubicloud: %s %s: %v", method, path, err), c.token))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Type, Message string
				Details       map[string]any `json:"details"` // field -> why, e.g. size -> insufficient quota
			} `json:"error"`
		}
		json.Unmarshal(b, &e)
		msg := cmp.Or(e.Error.Message, strings.TrimSpace(string(b)), resp.Status)
		for _, k := range slices.Sorted(maps.Keys(e.Error.Details)) {
			msg += fmt.Sprintf("; %s: %v", k, e.Error.Details[k])
		}
		return &Error{Status: resp.StatusCode, Type: cloud.Scrub(e.Error.Type, c.token), Message: cloud.Scrub(msg, c.token)}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("ubicloud: %s %s: %w", method, path, err)
		}
	}
	return nil
}

// network returns the workers' private subnet, making it and its firewall (no rules: nothing
// inbound) the first time. A VM made without a subnet gets one whose firewall is open to all.
func (c *Conn) network(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Checked again on every create (one request): its firewall may have been changed meanwhile.
	var ps struct {
		ID        string `json:"id"`
		Firewalls []struct {
			Name  string `json:"name"`
			Rules *[]any `json:"firewall_rules"` // absent is not "none": it is refused`
		} `json:"firewalls"`
	}
	name := c.prefix + "net"
	fwName := c.prefix + "closed"
	err := c.do(ctx, "GET", c.path("/private-subnet/%s", name), nil, &ps)
	if err == nil {
		// One made before (or by someone else): used only with exactly Pitlane's closed
		// firewall attached, still without rules.
		if len(ps.Firewalls) != 1 || ps.Firewalls[0].Name != fwName || !empty(ps.Firewalls[0].Rules) {
			return "", fmt.Errorf("subnet %s does not have only firewall %s without rules attached; Pitlane starts no worker in it (delete the subnet, or fix its firewall)", name, fwName)
		}
	}
	if errors.Is(err, cloud.ErrNotFound) {
		var fw struct {
			ID    string `json:"id"`
			Rules *[]any `json:"firewall_rules"`
		}
		err = c.do(ctx, "GET", c.path("/firewall/%s", fwName), nil, &fw)
		if errors.Is(err, cloud.ErrNotFound) {
			err = c.do(ctx, "POST", c.path("/firewall/%s", fwName), map[string]any{
				"description": "Pitlane workers: nothing inbound (workers connect out to the server)"}, &fw)
		}
		if err != nil {
			return "", fmt.Errorf("the workers' firewall: %w", err)
		}
		if !empty(fw.Rules) {
			return "", fmt.Errorf("firewall %s has rules, or the provider did not list them; Pitlane wants it without any (nothing inbound)", fwName)
		}
		err = c.do(ctx, "POST", c.path("/private-subnet/%s", name), map[string]any{"firewall_id": fw.ID}, &ps)
	}
	if err != nil {
		return "", fmt.Errorf("the workers' subnet: %w", err)
	}
	c.subnet = ps.ID
	return c.subnet, nil
}

// Tidy deletes the workers' subnet and firewall. The subnet goes first: a firewall in use
// cannot be deleted.
func (c *Conn) Tidy(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var gone []string
	for _, r := range [][2]string{{"private-subnet", c.prefix + "net"}, {"firewall", c.prefix + "closed"}} {
		path := c.path("/%s/%s", r[0], r[1])
		var got struct {
			ID string `json:"id"`
		}
		err := c.do(ctx, "GET", path, nil, &got)
		if errors.Is(err, cloud.ErrNotFound) {
			continue
		}
		if err == nil {
			err = c.do(ctx, "DELETE", path, nil, nil)
		}
		if err != nil && !errors.Is(err, cloud.ErrNotFound) {
			return gone, fmt.Errorf("deleting %s %s: %w", r[0], r[1], err)
		}
		gone = append(gone, r[0]+" "+r[1])
	}
	c.subnet = ""
	return gone, nil
}

func (c *Conn) create(ctx context.Context, name, size, image, script string) (vm, error) {
	if !strings.HasPrefix(name, c.prefix) || !validName.MatchString(name) {
		return vm{}, fmt.Errorf("ubicloud: VM name %q: want %s plus lowercase letters, digits and -", name, c.prefix)
	}
	if len(script) > MaxScript {
		return vm{}, fmt.Errorf("ubicloud: boot script of %d bytes, at most %d", len(script), MaxScript)
	}
	subnet, err := c.network(ctx)
	if err != nil {
		return vm{}, err
	}
	in := map[string]any{"public_key": c.pubKey, "size": size, "boot_image": cmp.Or(image, c.bootImage),
		"enable_ip4": true, "private_subnet_id": subnet, "init_script": script}
	var v vm
	err = c.do(ctx, "POST", c.path("/vm/%s", name), in, &v)
	return v, err
}

func (c *Conn) Provision(ctx context.Context, spec cloud.WorkerSpec) (cloud.Worker, error) {
	v, err := c.create(ctx, spec.Name, spec.Size, spec.Image, spec.Script)
	if err != nil {
		return cloud.Worker{}, err
	}
	return v.worker(), nil
}

func (c *Conn) Status(ctx context.Context, id string) (cloud.Worker, error) {
	var v vm
	err := c.do(ctx, "GET", c.path("/vm/%s", id), nil, &v)
	if errors.Is(err, cloud.ErrNotFound) {
		return cloud.Worker{ID: id, State: cloud.StateGone}, nil
	}
	return v.worker(), err
}

func (c *Conn) List(ctx context.Context) ([]cloud.Worker, error) {
	var out []cloud.Worker
	after := ""
	for range 100 {
		q := url.Values{"page_size": {"100"}, "order_column": {"name"}}
		if after != "" {
			q.Set("start_after", after)
		}
		var page struct {
			Items []vm `json:"items"`
		}
		if err := c.do(ctx, "GET", c.path("/vm")+"?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, v := range page.Items {
			if strings.HasPrefix(v.Name, c.prefix) {
				out = append(out, v.worker())
			}
		}
		if len(page.Items) < 100 {
			return out, nil
		}
		after = page.Items[len(page.Items)-1].Name
	}
	return out, fmt.Errorf("ubicloud: more than 10000 VMs")
}

func (c *Conn) Destroy(ctx context.Context, id string) error {
	err := c.do(ctx, "DELETE", c.path("/vm/%s", id), nil, nil)
	if errors.Is(err, cloud.ErrNotFound) {
		return nil
	}
	return err
}

// version is a release as a machine image version label.
func version(release string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, release)
}

type imageVersion struct {
	Version    string  `json:"version"`
	State      *string `json:"state"`
	ArchiveMiB int64   `json:"archive_size_mib"`
}

func (c *Conn) versions(ctx context.Context) ([]imageVersion, error) {
	return c.versionsOf(ctx, c.image)
}

func (c *Conn) versionsOf(ctx context.Context, image string) ([]imageVersion, error) {
	var out struct {
		Items []imageVersion `json:"items"`
	}
	err := c.do(ctx, "GET", c.path("/machine-image/%s/version", image), nil, &out)
	if errors.Is(err, cloud.ErrNotFound) {
		return nil, nil
	}
	return out.Items, err
}

// Image is the machine image of release when it is ready, else "".
func (c *Conn) Image(ctx context.Context, release string) (string, error) {
	if !c.bake {
		return "", nil
	}
	vs, err := c.versions(ctx)
	if err != nil {
		return "", err
	}
	for _, v := range vs {
		if v.Version == version(release) && v.State != nil && *v.State == "ready" {
			return c.image + "@" + v.Version, nil
		}
	}
	return "", nil
}

// BakeSize is the size of a bake VM.
func (c *Conn) BakeSize() string { return bakeSize }

// Bake makes the machine image of release: VM name runs script, which installs everything and
// powers off; its disk becomes version <release> of the image and the VM is deleted.
func (c *Conn) Bake(ctx context.Context, name, release, script string, started func(id string)) (img string, err error) {
	if !c.bake {
		return "", fmt.Errorf("ubicloud: bake is off for this provider: %w", cloud.ErrRefused)
	}
	if !strings.HasPrefix(name, c.prefix+cloud.BakeTag) {
		return "", fmt.Errorf("ubicloud: bake VM name %q lacks %s: %w", name, c.prefix+cloud.BakeTag, cloud.ErrRefused)
	}
	return c.bakeInto(ctx, name, "", script, c.image, version(release), started, nil)
}

// warmName is the machine image of a prepared disk (cloud.WarmKey).
func (c *Conn) warmName(key string) string { return c.image + "-" + key }

// WarmImages lists the versions of a prepared disk.
func (c *Conn) WarmImages(ctx context.Context, key string) ([]cloud.WarmImage, error) {
	vs, err := c.versionsOf(ctx, c.warmName(key))
	var out []cloud.WarmImage
	for _, v := range vs {
		out = append(out, cloud.WarmImage{Ref: c.warmName(key) + "@" + v.Version, Version: v.Version,
			Ready: v.State != nil && *v.State == "ready", MiB: v.ArchiveMiB})
	}
	return out, err
}

// BakeWarm builds a version of a prepared disk (cloud.WarmBaker).
func (c *Conn) BakeWarm(ctx context.Context, b cloud.WarmBake) (string, error) {
	if !c.bake {
		return "", fmt.Errorf("ubicloud: bake is off for this provider: %w", cloud.ErrRefused)
	}
	if !strings.HasPrefix(b.Name, c.prefix+cloud.BakeTag) || b.Capture == nil || b.From == "" {
		return "", fmt.Errorf("ubicloud: a prepared disk needs a bake VM name, its release image and a capture check: %w", cloud.ErrRefused)
	}
	return c.bakeInto(ctx, b.Name, b.From, b.Script, c.warmName(b.Key), version(b.Version), b.Started, b.Capture)
}

// DeleteWarm deletes a version of a prepared disk.
func (c *Conn) DeleteWarm(ctx context.Context, key, ver string) error {
	err := c.do(ctx, "DELETE", c.path("/machine-image/%s/version/%s", c.warmName(key), version(ver)), nil, nil)
	if errors.Is(err, cloud.ErrNotFound) {
		return nil
	}
	return err
}

// bakeInto runs script on VM name, booted from image from ("" the boot image), waits for it to
// end and stop, and captures its disk as version ver of image (once capture, when given, says
// yes). The VM is deleted either way.
func (c *Conn) bakeInto(ctx context.Context, name, from, script, image, ver string, started func(id string), capture func(context.Context) error) (img string, err error) {
	v, err := c.create(ctx, name, bakeSize, from, script)
	if err != nil {
		return "", fmt.Errorf("bake VM: %w", err)
	}
	started(v.ID)
	captured := false
	defer func() {
		if captured {
			return // the capture deletes the VM; the server confirms it is gone
		}
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if derr := c.Destroy(dctx, v.ID); derr != nil {
			err = errors.Join(err, fmt.Errorf("%w: deleting %s: %w", cloud.ErrCleanup, name, derr))
		}
	}()
	// Wait for the script: its marker on the serial console, or the VM stopped by its poweroff.
	marked := false // the script's own end marker was seen
	for done := false; !done; {
		if err := sleep(ctx, c.Poll); err != nil {
			return "", fmt.Errorf("bake VM %s did not finish: %w", name, err)
		}
		var log struct {
			Status string  `json:"status"`
			Output *string `json:"output"`
		}
		if err := c.do(ctx, "GET", c.path("/vm/%s/serial-log", v.ID)+"?refresh=true", nil, &log); err == nil && log.Output != nil {
			lines := consoleLines(*log.Output)
			if i := slices.Index(lines, cloud.BakeFailed); i >= 0 {
				return "", fmt.Errorf("bake script failed on %s; its last lines:\n%s", name, strings.Join(lines[max(0, i-25):i], "\n"))
			}
			marked = hasMarker(lines, cloud.BakeDone)
			done = marked
		}
		st, err := c.Status(ctx, v.ID)
		if err != nil {
			return "", err
		}
		switch st.State {
		case cloud.StateStopped:
			done = true
		case cloud.StateGone, cloud.StateDeleting, cloud.StateFailed:
			return "", fmt.Errorf("bake VM %s is %s", name, st.State)
		}
	}
	for {
		st, err := c.Status(ctx, v.ID)
		if err != nil {
			return "", err
		}
		if st.State == cloud.StateStopped {
			break
		}
		if st.State == cloud.StateRunning {
			if err := c.do(ctx, "POST", c.path("/vm/%s/stop", v.ID), nil, nil); err != nil {
				return "", fmt.Errorf("stopping bake VM %s: %w", name, err)
			}
		}
		if err := sleep(ctx, c.Poll); err != nil {
			return "", fmt.Errorf("bake VM %s did not stop: %w", name, err)
		}
	}
	if capture != nil {
		// A prepared disk is captured only after its script cleaned it: a VM that stopped
		// without the end marker may still hold the agent's state and logs.
		// The console is fetched in the background (a fresh fetch answers "created" with no
		// output), so it is read again for a while after the stop before the disk is refused.
		for i := 0; !marked; i++ {
			if i == markerReads {
				return "", fmt.Errorf("not captured: %s stopped without its script's end marker", name)
			}
			if err := sleep(ctx, c.Poll); err != nil {
				return "", fmt.Errorf("not captured: waiting for %s's console: %w", name, err)
			}
			var log struct {
				Status string  `json:"status"`
				Output *string `json:"output"`
			}
			if err := c.do(ctx, "GET", c.path("/vm/%s/serial-log", v.ID)+"?refresh=true", nil, &log); err == nil && log.Output != nil {
				marked = hasMarker(consoleLines(*log.Output), cloud.BakeDone)
			}
		}
		if err := capture(ctx); err != nil {
			return "", fmt.Errorf("not captured: %w", err)
		}
	}
	vs, err := c.versionsOf(ctx, image)
	if err != nil {
		return "", err
	}
	in := map[string]any{"vm": v.ID, "destroy_source": true}
	if vs == nil {
		in["version"] = ver
		err = c.do(ctx, "POST", c.path("/machine-image/%s", image), in, nil)
	} else {
		err = c.do(ctx, "POST", c.path("/machine-image/%s/version/%s", image, ver), in, nil)
	}
	if err != nil {
		return "", fmt.Errorf("capturing the image: %w", err)
	}
	captured = true // the image's capture deletes the VM
	for {
		vs, err := c.versionsOf(ctx, image)
		if err != nil {
			return "", err
		}
		for _, x := range vs {
			if x.Version != ver || x.State == nil {
				continue
			}
			switch *x.State {
			case "ready":
				return image + "@" + ver, nil
			case "failed", "destroying":
				return "", fmt.Errorf("image %s@%s is %s", image, ver, *x.State)
			}
		}
		if err := sleep(ctx, c.Poll); err != nil {
			return "", fmt.Errorf("image %s@%s not ready: %w", image, ver, err)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// consoleLines is a serial log's lines without carriage returns, colours or surrounding blanks.
// A marker counts only as a whole line: the script's own traced lines name the markers too.
// markerReads is how many console reads after a prepared disk's VM stopped may look for its
// script's end marker (with Poll 15s, about two minutes).
const markerReads = 8

// hasMarker reports whether a console line ends with the marker: the script prints it on a
// line of its own, but a login prompt without a newline may share that line.
func hasMarker(lines []string, marker string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.HasSuffix(l, marker) })
}

func consoleLines(s string) []string {
	lines := strings.Split(ansiRE.ReplaceAllString(s, ""), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(strings.ReplaceAll(l, "\r", ""))
	}
	return lines
}

// empty is a rule list the provider listed, without rules.
func empty(rules *[]any) bool { return rules != nil && len(*rules) == 0 }

var _ cloud.WarmBaker = (*Conn)(nil)
