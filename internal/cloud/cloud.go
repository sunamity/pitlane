// Package cloud is the server's overflow capacity: connectors that start and remove worker
// machines at a cloud provider, and the pure decision of when to (Plan). A worker joins like any
// machine (a one-time join code, the public TLS listener, outbound only) and pulls jobs; the
// scheduler knows only that it is provisioned, and ranks it below the org's own machines.
//
// A connector implements Provider. Kinds that can boot from a prepared disk image also implement
// Baker, so a worker starts with Docker, pitlane and the base image already on disk and its boot
// script only joins. A kind that reclaims workers (spot instances) reports Worker.EndsAt, and the
// control loop drains the worker; jobs cut off are requeued like after any machine loss.
package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Size is a worker size: what one worker gives jobs (Pitlane's budget there, not the raw VM) and
// what it costs.
type Size struct {
	Name        string
	CPUs        float64
	Mem         int64   // bytes jobs may use
	CostPerHour float64 // 0: unknown
	// Limits are the class limits of a worker of this size (api.CloudSize.Limits): they stand
	// in for the settings limits on it, but a class the settings hold stays held.
	Limits map[string]int
}

// WorkerSpec is a worker to start.
type WorkerSpec struct {
	Name   string // unique, with the connector's prefix; also the machine name
	Size   string
	Image  string // a baked image (Baker.Image); "" boots the kind's stock image
	Script string // run as root at first boot: joins the server (and installs pitlane first without Image)
}

// Worker states, as a connector reports them.
const (
	StateStarting = "starting" // being created or booting
	StateRunning  = "running"
	StateStopped  = "stopped"
	StateDeleting = "deleting" // being deleted: still there, and still billed
	StateGone     = "gone"     // deleted
	StateFailed   = "failed"
)

// Worker is a worker as its provider sees it.
type Worker struct {
	ID     string
	Name   string
	Size   string
	State  string
	EndsAt *time.Time // the provider reclaims it then (a spot interruption notice)
}

// Provider is a connector to one provider account.
type Provider interface {
	// Provision starts a worker. It returns once the provider accepted it; the worker boots on.
	Provision(ctx context.Context, spec WorkerSpec) (Worker, error)
	// Status returns one worker by its id, or by the name this server gave it; one the provider
	// does not know is StateGone, not an error.
	Status(ctx context.Context, id string) (Worker, error)
	// List returns this server's workers only (by the name prefix it was made with), any state.
	List(ctx context.Context) ([]Worker, error)
	// Destroy deletes a worker. A worker that is already gone is no error.
	Destroy(ctx context.Context, id string) error
}

// Baker is a Provider that boots workers from an image it prepares once per release.
type Baker interface {
	// Image returns the ready image for release, or "" when there is none yet.
	Image(ctx context.Context, release string) (string, error)
	// Bake prepares that image: it starts a VM named name (the server's, with Config.Prefix and
	// BakeTag) that runs script (which installs everything, prints BakeDone to the serial console
	// and powers off, or BakeFailed), captures its disk and deletes it. It calls started with the
	// VM's id as soon as the provider gives one, before it returns: the server records it, so a
	// restart finds the VM. On failure it tries to delete the VM itself, and wraps ErrCleanup
	// into its error when that failed. It blocks until the image is ready, minutes; ctx bounds it.
	Bake(ctx context.Context, name, release, script string, started func(id string)) (string, error)
	// BakeSize is the size of the VM Bake starts, one of the kind's sizes: the server counts it
	// against the caps like a worker.
	BakeSize() string
}

// WarmBaker is a Baker that also keeps prepared disks of projects (api.WarmSpec): the release
// image after a project's warm scope ran once on it, so a worker starts with that project's
// images, caches and snapshot copy already on disk. Each project has a disk of its own (WarmKey)
// with versions.
type WarmBaker interface {
	Baker
	// WarmImages lists the versions of the prepared disk key, any state, oldest first.
	WarmImages(ctx context.Context, key string) ([]WarmImage, error)
	// BakeWarm boots VM b.Name from b.From, runs b.Script and waits for it as Bake does, calling
	// b.Started as Bake calls started. Once the script ended and the VM stopped, it asks
	// b.Capture: the disk becomes version b.Version of b.Key only if that returns nil, else the
	// VM is deleted. It blocks until the version is ready and returns its ref (WorkerSpec.Image).
	BakeWarm(ctx context.Context, b WarmBake) (string, error)
	// DeleteWarm deletes a version of key; one that is gone is no error.
	DeleteWarm(ctx context.Context, key, version string) error
}

// WarmBake is one build of a prepared disk (WarmBaker.BakeWarm).
type WarmBake struct {
	Name    string // the VM's: Config.Prefix + BakeTag + ...
	From    string // the image it boots from: the release image (Baker.Image)
	Script  string
	Key     string // WarmKey of the project
	Version string
	Started func(id string)
	// Capture is asked once the script ended and the VM stopped; an error keeps the disk out.
	Capture func(ctx context.Context) error
}

// WarmImage is a version of a prepared disk (WarmBaker.WarmImages).
type WarmImage struct {
	Ref     string // what WorkerSpec.Image takes
	Version string
	Ready   bool
	MiB     int64 // the stored size the provider bills, 0 while unknown
}

// WarmKey names a project's prepared disk at a provider: short, and the same for the same org
// and project.
func WarmKey(org, project string) string {
	h := sha256.Sum256([]byte(org + "/" + project))
	return "w" + hex.EncodeToString(h[:5])
}

// WarmVersion is the version label of a prepared disk built at commit with release, at t:
// "<release>-<12 hex of commit>-<UTC yyyymmddhhmm>", in the characters image labels take.
func WarmVersion(release, commit string, t time.Time) string {
	return label(release) + "-" + commit[:min(12, len(commit))] + "-" + t.UTC().Format("200601021504")
}

// WarmRelease is the release part of a WarmVersion label ("" for another label): a worker
// boots only from a prepared disk built with the server's release.
func WarmRelease(version string) string {
	parts := strings.Split(version, "-")
	if len(parts) < 3 || len(parts[len(parts)-1]) != 12 || len(parts[len(parts)-2]) != 12 {
		return ""
	}
	return strings.Join(parts[:len(parts)-2], "-")
}

// WarmCommit is the commit prefix (12 hex) of a WarmVersion label ("" for another label).
func WarmCommit(version string) string {
	if WarmRelease(version) == "" {
		return ""
	}
	parts := strings.Split(version, "-")
	return parts[len(parts)-2]
}

// WarmBuiltWith reports whether version is a prepared disk's label (WarmVersion) built with
// release.
func WarmBuiltWith(version, release string) bool {
	r := WarmRelease(version)
	return r != "" && r == label(release)
}

// WarmBuilt is the UTC build time a WarmVersion label ends with ("yyyymmddhhmm"; "" for another
// label): the newer of two versions has the larger one.
func WarmBuilt(version string) string {
	if WarmRelease(version) == "" {
		return ""
	}
	parts := strings.Split(version, "-")
	return parts[len(parts)-1]
}

// label maps s to the characters an image version label takes.
func label(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, s)
}

// Tidier is a Provider with resources of its own besides workers, such as their network. Tidy
// deletes them; the server calls it once cloud overflow is off and no worker of its is left. It
// returns what it deleted.
type Tidier interface {
	Tidy(ctx context.Context) ([]string, error)
}

// BakeTag follows Config.Prefix in the name of a bake VM. The server records a bake VM like a
// worker before it is made; one no record owns is deleted as an orphan.
const BakeTag = "bake-"

// Markers a bake script prints on the serial console.
const (
	BakeDone   = "PITLANE-BAKE-DONE"
	BakeFailed = "PITLANE-BAKE-FAILED"
)

// Config is what a connector is made from.
type Config struct {
	Provider   api.CloudProvider
	Credential string
	// Prefix starts every name the connector makes, so List finds only this server's workers
	// even in an account others use too (e.g. "pitlane-3fa9c2-").
	Prefix string
	HTTP   *http.Client
}

// ErrNotFound is what connectors wrap for a worker the provider does not know.
var ErrNotFound = errors.New("not found")

// ErrRefused is what connectors wrap for the provider's definite no to a request (a 4xx answer):
// nothing was made. Any other Provision error leaves it open whether the worker exists, so the
// server keeps its record until the provider's list settles it.
var ErrRefused = errors.New("refused")

// ErrCleanup is what Bake wraps when it could not delete its VM after a failure: the VM may
// still be there, billed, until the server's own delete succeeds.
var ErrCleanup = errors.New("the bake VM was not deleted")

// Factory makes a connector.
type Factory func(Config) (Provider, error)

type kind struct {
	f     Factory
	sizes func() []Size
}

// kinds is filled by Register from init functions only, so it needs no lock.
var kinds = map[string]kind{}

// Register adds a kind: its factory, and its sizes, smallest first. Call it from init.
func Register(name string, f Factory, sizes func() []Size) {
	kinds[name] = kind{f, sizes}
}

// Kinds lists the registered kinds.
func Kinds() []string {
	return slices.Sorted(maps.Keys(kinds))
}

// New makes a connector of cfg.Provider.Kind.
func New(cfg Config) (Provider, error) {
	f := kinds[cfg.Provider.Kind].f
	if f == nil {
		return nil, fmt.Errorf("unknown kind %q (known: %v)", cfg.Provider.Kind, Kinds())
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	return f(cfg)
}

// BuiltinSizes lists a kind's sizes as it offers them, nil for an unknown kind.
func BuiltinSizes(name string) []Size {
	k, ok := kinds[name]
	if !ok {
		return nil
	}
	return k.sizes()
}

// SelectSizes applies a provider's sizes setting to what its kind offers: only the sizes named
// (all when none is), each with the cost per hour set there, if any. Smallest first.
func SelectSizes(offered []Size, want []api.CloudSize) ([]Size, error) {
	if len(want) == 0 {
		return offered, nil
	}
	var out []Size
	for _, w := range want {
		i := slices.IndexFunc(offered, func(s Size) bool { return s.Name == w.Name })
		if i < 0 {
			var names []string
			for _, s := range offered {
				names = append(names, s.Name)
			}
			return nil, fmt.Errorf("size %q is not offered (offered: %v)", w.Name, names)
		}
		s := offered[i]
		if w.CostPerHour > 0 {
			s.CostPerHour = w.CostPerHour
		}
		for class, n := range w.Limits {
			if class == "" || n < 0 {
				return nil, fmt.Errorf("size %q: limit %s=%d: give a class and a limit >= 0", w.Name, class, n)
			}
		}
		s.Limits = w.Limits
		out = append(out, s)
	}
	sort.SliceStable(out, func(a, b int) bool {
		return out[a].CPUs < out[b].CPUs || out[a].CPUs == out[b].CPUs && out[a].Mem < out[b].Mem
	})
	return out, nil
}

// MaxErrorText bounds a provider's error text as Pitlane keeps it (Scrub).
const MaxErrorText = 400

var joinCodeRE = regexp.MustCompile(regexp.QuoteMeta(api.JoinCodePrefix) + `[A-Za-z0-9_-]+`)

// Scrub makes a provider's answer fit to log, record and show: secrets (a credential) and
// join codes are masked, and it is cut to MaxErrorText. A provider may echo a request back,
// such as a boot script with its join code.
func Scrub(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	s = joinCodeRE.ReplaceAllString(s, api.JoinCodePrefix+"[redacted]")
	if len(s) > MaxErrorText {
		s = strings.ToValidUTF8(s[:MaxErrorText], "") + "…"
	}
	return s
}
