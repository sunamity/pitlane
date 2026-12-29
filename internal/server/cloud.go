package server

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/ubicloud" // the Ubicloud connector, registered by its import
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// Cloud overflow (internal/cloud): every cloudEvery the server compares the queue with its
// machines and the workers it started, and starts, drains or deletes workers by cloud.Decide.
// Provider credentials are stored sealed with a key in the data directory (cloud.key), so a
// copy of the database alone does not give them away.

const (
	cloudEvery    = 15 * time.Second
	cloudKeep     = 7 * 24 * time.Hour // gone workers stay listed this long
	bakeTimeout   = 45 * time.Minute
	offQuiet      = 5 * time.Minute // off with nothing left: how often the loop still checks
	maxActions    = 20
	creatingGrace = 2 * time.Minute
	// unclearHold is how long a worker the provider never confirmed holds its slot, from its
	// create, an unclear answer or the server's start, whichever is last: a VM may still appear
	// that long after.
	unclearHold = 15 * time.Minute
	// lateCreate is how long after such a worker is given up its provider is not removed.
	lateCreate     = time.Hour
	allJobs        = math.MaxInt32 // the loop reads every queued and running job, not a page
	inviteSlack    = 5 * time.Minute
	backoffFirst   = time.Minute
	backoffMax     = 30 * time.Minute
	bootSamples    = 10
	sealedPrefix   = "sealed:v1:"
	cloudActor     = "cloud"
	workerNameRand = 6
)

type cloudState struct {
	gcm    cipher.AEAD // seals credentials with cloud.key
	prefix string      // starts every name this server makes at a provider

	mu        sync.Mutex
	conns     map[string]cloudConn // by provider name
	backoff   map[string]backoff
	bakes     map[bakeID]*bake      // the last bake of each image in this process
	images    map[string]readyImage // provider -> its ready image
	warm      map[bakeID]warmList   // a prepared disk's versions as last listed
	warmAt    time.Time             // the last listing of the prepared disks (listWarm); the loop's
	lastScale time.Time
	lastPrune time.Time // only the loop's goroutine uses it
	decision  string
	decidedAt time.Time
	lastErr   string
	notes     []string
	bg        sync.WaitGroup
	admit     sync.Mutex // held by a config change, a record's creation and a tidy: one at a time
	every     time.Duration
	actions   []api.CloudAction
	stopping  bool            // set before shutdown waits for bg: no bake starts then
	tidied    map[string]bool // providers whose own resources Tidy deleted while off; under admit
	// creates are the workers whose create call runs, and bakes that run: a lookup that finds no
	// VM proves nothing.
	creates    map[string]bool
	started    time.Time    // when this server started: a create of an earlier one may still land
	http       *http.Client // the connectors' (nil: the default); tests answer in memory
	quietTill  time.Time    // off and nothing left: the next reconcile then
	offCounted func()       // tests only: runs once an off pass has counted what is left

	// Prepared disks' versions found broken that are still to delete at their providers
	// (cloud_warm.go): no worker boots from one of those.
	warmDrops map[warmDropID]warmDrop
	// Versions deleted while the server runs: never chosen again, though a listing taken before
	// the delete may still show one (versions are never reused).
	warmGone map[warmDropID]bool
	warmWait time.Duration // the longest a create waits for a listing (tests shorten it)
	// life ends when the server stops (stop): background work such as a bake runs under it, so
	// shutdown does not wait for it.
	life context.Context
	stop context.CancelFunc
}

type cloudConn struct {
	fp string // what it was made from: rebuilt when that changes
	p  cloud.Provider
}

type backoff struct {
	until time.Time
	n     int
	err   string
}

// bake is a bake this process runs or ran: the release image, or a project's prepared disk
// (warm.go). Its VM has a worker record (worker) like any, which the loop leaves to the bake while
// it runs within its limit, and removes like any once it has not. One runs per provider at a time.
type bake struct {
	conn     cloud.Provider // the connector it bakes with: its failure holds for that one only
	provider string
	release  string
	worker   string // its VM's record
	since    time.Time
	limit    time.Duration // how long it may run
	running  bool
	// cancel ends it, its VM deleted then; a cause other than context.Canceled is why it failed.
	cancel context.CancelCauseFunc
	err    string
	failed time.Time
	made   string // what it makes: "image" or "prepared disk"
	// finish takes its result once its VM is removed (nil: none), with its event's data.
	finish   func(ctx context.Context, img string, err error, data map[string]any)
	warmBake // a prepared disk's build: its project and job
}

// bakeID names what a bake makes, in cloudState.bakes and warm: a provider's release image
// (project "") or a project's prepared disk there.
type bakeID struct{ provider, project string }

// what says what b builds.
func (b *bake) what() string {
	if b.project != "" {
		return "the prepared disk of " + b.project
	}
	return "the image of " + b.release
}

func newCloudState(dataDir string) (*cloudState, error) {
	key, err := loadOrCreateKey(filepath.Join(dataDir, "cloud.key"))
	if err != nil {
		return nil, fmt.Errorf("the cloud credential key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte("pitlane cloud prefix "), key...))
	life, stop := context.WithCancel(context.Background())
	c := &cloudState{gcm: gcm, prefix: "pitlane-" + hex.EncodeToString(sum[:3]) + "-", every: cloudEvery, warmWait: warmListWait, life: life, stop: stop}
	c.reset(time.Time{})
	return c, nil
}

// reset forgets what the loop holds in memory only, as a restart does; it starts at now. The
// tests play a restart with it.
func (c *cloudState) reset(now time.Time) {
	c.conns, c.backoff, c.bakes, c.images = map[string]cloudConn{}, map[string]backoff{}, map[bakeID]*bake{}, map[string]readyImage{}
	c.warm, c.warmAt, c.warmDrops, c.warmGone = map[bakeID]warmList{}, time.Time{}, map[warmDropID]warmDrop{}, map[warmDropID]bool{}
	c.tidied, c.creates = map[string]bool{}, map[string]bool{}
	c.quietTill, c.lastScale, c.started = time.Time{}, time.Time{}, now
}

// seal encrypts a credential for org's provider; open reverses it.
func (c *cloudState) seal(org, provider, plain string) (string, error) {
	gcm := c.gcm
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	out := gcm.Seal(nonce, nonce, []byte(plain), []byte(org+"/"+provider))
	return sealedPrefix + base64.StdEncoding.EncodeToString(out), nil
}

func (c *cloudState) open(org, provider, sealed string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	if err != nil || !strings.HasPrefix(sealed, sealedPrefix) {
		return "", errors.New("the stored credential is not sealed by this server")
	}
	gcm := c.gcm
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("the stored credential is cut short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(org+"/"+provider))
	if err != nil {
		return "", errors.New("the stored credential does not open with this server's cloud.key (put it again)")
	}
	return string(plain), nil
}

// redact is a config as cloud.config_get shows it: no credential, only whether one is set.
func redact(c api.CloudConfig) api.CloudConfig {
	c.Providers = slices.Clone(c.Providers)
	for i := range c.Providers {
		c.Providers[i].CredentialSet = c.Providers[i].Credential != ""
		c.Providers[i].Credential = ""
	}
	if c.Providers == nil {
		c.Providers = []api.CloudProvider{}
	}
	return c
}

func (s *Server) cloudConfigGet(c *call) (any, error) {
	cfg, err := s.store.CloudConfig(c.r.Context(), c.org())
	return redact(cfg), err
}

func (s *Server) cloudConfigPut(c *call) (any, error) {
	var in api.CloudConfig
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	pol, err := cloud.ParsePolicy(in)
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "%v", err)
	}
	seen := map[string]bool{}
	for i := range in.Providers {
		p := &in.Providers[i]
		if !store.ValidName(p.Name) || seen[p.Name] || p.Name == cloud.LabelCloud {
			return nil, api.E(api.CodeBadRequest, "", "provider name %q: want a unique name like ubicloud-de (lowercase letters, digits, - _ .), not %q", p.Name, cloud.LabelCloud)
		}
		seen[p.Name] = true
		if err := store.CheckLabels(p.Labels); err != nil {
			return nil, err
		}
		offered := cloud.BuiltinSizes(p.Kind)
		if offered == nil {
			return nil, api.E(api.CodeBadRequest, "", "provider %s: unknown kind %q (known: %v)", p.Name, p.Kind, cloud.Kinds())
		}
		if _, err := cloud.ParseProvider(*p, offered, pol.MaxWorkers); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
		}
		// The kind's own settings, checked by making a connector (it makes no request).
		if _, err := cloud.New(cloud.Config{Provider: *p, Credential: "check", Prefix: s.cloud.prefix}); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
		}
		p.CredentialSet = false
		if p.Credential != "" {
			if p.Credential, err = s.cloud.seal(org, p.Name, strings.TrimSpace(p.Credential)); err != nil {
				return nil, err
			}
		}
	}
	// One provider per account: two names on one account would each take the other's VMs for
	// orphans, and delete them.
	if in.Providers == nil {
		in.Providers = []api.CloudProvider{}
	}
	// Under admit: config changes, worker reservations and bake starts happen one at a time, so
	// each sees what the others did.
	s.cloud.admit.Lock()
	defer s.cloud.admit.Unlock()
	if err := s.providersEmpty(ctx, org, in); err != nil {
		return nil, err
	}
	out, err := s.store.PutCloudConfig(ctx, org, in, c.p.Name, func(old api.CloudConfig, live []api.CloudWorker) (api.CloudConfig, error) {
		for i := range in.Providers {
			// Write-only: an empty one keeps the stored one, but only for the same endpoint: a
			// token is never sent anywhere but where it was put for.
			p := &in.Providers[i]
			if o, ok := named(old.Providers, p.Name); ok && p.Credential == "" && o.Kind == p.Kind && endpoint(o) == endpoint(*p) {
				p.Credential = o.Credential
			}
		}
		if err := s.providerInUse(old, in, live); err != nil {
			return in, err
		}
		if err := oneAccountEach(old, in); err != nil {
			return in, err
		}
		// Turning overflow off always works: it is the emergency stop. A bake's VM, running or
		// not deleted yet, holds its place in the caps like a worker (capsHold).
		if in.Enabled {
			if err := capsHold(pol, old, in, live); err != nil {
				return in, err
			}
		}
		return in, nil
	})
	if err != nil {
		return nil, err
	}
	return redact(out), nil
}

// oneAccountEach refuses two providers on one account: each would take the other's VMs for
// orphans, and delete them. Only a pair stored so already (before this check) is kept, and only
// while overflow is off: turning it off is the emergency stop. The loop leaves such a pair alone.
func oneAccountEach(old, in api.CloudConfig) error {
	byAccount := map[string]api.CloudProvider{}
	for _, p := range in.Providers {
		other, ok := byAccount[owner(p)]
		if !ok {
			byAccount[owner(p)] = p
			continue
		}
		if in.Enabled || !storedAs(old, other) || !storedAs(old, p) {
			return api.E(api.CodeConflict, "keep one of them", "providers %s and %s are the same %s account: one provider per account", other.Name, p.Name, p.Kind)
		}
	}
	return nil
}

// storedAs reports whether old has p under its name on the same account.
func storedAs(old api.CloudConfig, p api.CloudProvider) bool {
	o, ok := named(old.Providers, p.Name)
	return ok && owner(o) == owner(p)
}

// providersEmpty refuses a config that removes a provider, or changes its account, while the
// provider still lists VMs of this server (a crash, or a create it finished late, can leave one
// without a record): unconfigured, they would run on, billed, unseen. Every VM this server makes,
// a bake's too, has a record first, so a record the provider never confirmed is what may still
// land. Under admit.
func (s *Server) providersEmpty(ctx context.Context, org string, in api.CloudConfig) error {
	old, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return err
	}
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return err
	}
	for _, o := range old.Providers {
		if sameAccount(in.Providers, o) {
			continue
		}
		// A create the provider never confirmed may still land after its slot was given up
		// (unclearHold): the provider stays while that could happen, so the loop sees the VM.
		// Under admit no new record starts meanwhile; one live now may go gone before the
		// transaction, so a live one blocks too. Before the connector: this holds even when the
		// credential no longer opens.
		for _, w := range ws {
			if w.Provider == o.Name && w.ID == "" && (w.GoneAt == nil || s.now().Before(w.GoneAt.Add(lateCreate))) {
				after := "an hour after it is given up (cloud.status shows when)"
				if w.GoneAt != nil {
					after = w.GoneAt.Add(lateCreate).UTC().Format(time.DateTime) + " UTC"
				}
				return api.E(api.CodeConflict, "turn cloud overflow off and change it after "+after,
					"provider %s: %s %s was never confirmed by the provider, and its VM may still appear", o.Name, w.Kind(), w.Name)
			}
		}
		if o.Credential == "" {
			continue // it never had a credential: it made nothing
		}
		conn, err := s.cloudConn(org, o)
		if err != nil {
			return api.E(api.CodeConflict, "retry once the provider answers (put its credential again if it no longer opens)",
				"provider %s: cannot check that no VM of this server is left there: %s", o.Name, cloud.Scrub(err.Error()))
		}
		vms, err := conn.List(ctx)
		if err != nil {
			return api.E(api.CodeConflict, "retry once the provider answers", "provider %s: cannot check that no VM of this server is left there: %s", o.Name, cloud.Scrub(err.Error()))
		}
		if len(vms) > 0 {
			return api.E(api.CodeConflict, "turn cloud overflow off, wait until the VMs are gone, then change it",
				"provider %s still has %d VM(s) of this server (%s): removing it or changing its account now would leave them running unmanaged", o.Name, len(vms), vms[0].Name)
		}
	}
	return nil
}

// capsHold refuses lowering max_workers, a provider's max_workers or max_cpus below what the
// workers there hold now, and turning overflow on with caps below that: remove workers first. A
// cap left as it was passes, so an orphan counted over it does not lock the config. In the
// store's transaction.
func capsHold(pol cloud.Policy, old, in api.CloudConfig, live []api.CloudWorker) error {
	opol, _ := cloud.ParsePolicy(old)
	held := held(live)
	total := 0
	for _, h := range held {
		total += h.n
	}
	on := !old.Enabled // turned on now: every cap counts as new
	const next = "remove workers first (pitlane cloud remove NAME, or turn cloud overflow off) and lower it once they are gone"
	if (on || pol.MaxWorkers < opol.MaxWorkers) && total > pol.MaxWorkers {
		return api.E(api.CodeConflict, next, "max_workers %d is below the %d cloud workers there are now", pol.MaxWorkers, total)
	}
	for _, p := range in.Providers {
		o, ok := named(old.Providers, p.Name)
		if !ok {
			continue // new: nothing of it is there
		}
		pp, err := cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
		if err != nil {
			return err
		}
		opp, _ := cloud.ParseProvider(o, cloud.BuiltinSizes(o.Kind), opol.MaxWorkers)
		h := held[p.Name]
		if (on || pp.MaxWorkers < opp.MaxWorkers) && h.n > pp.MaxWorkers {
			return api.E(api.CodeConflict, next, "provider %s: max_workers %d is below its %d workers now", p.Name, pp.MaxWorkers, h.n)
		}
		if pp.MaxCPUs > 0 && (on || opp.MaxCPUs == 0 || pp.MaxCPUs < opp.MaxCPUs) && h.cpus > pp.MaxCPUs+1e-9 {
			return api.E(api.CodeConflict, next, "provider %s: max_cpus %g is below the %g vCPUs its workers hold now", p.Name, pp.MaxCPUs, h.cpus)
		}
	}
	return nil
}

// holding is what one provider's workers hold of the caps.
type holding struct {
	n    int
	cpus float64
}

// named is the provider of that name in ps.
func named(ps []api.CloudProvider, name string) (api.CloudProvider, bool) {
	i := slices.IndexFunc(ps, func(p api.CloudProvider) bool { return p.Name == name })
	if i < 0 {
		return api.CloudProvider{}, false
	}
	return ps[i], true
}

// sameAccount says ps still has p, on the same account (account).
func sameAccount(ps []api.CloudProvider, p api.CloudProvider) bool {
	q, ok := named(ps, p.Name)
	return ok && account(q) == account(p)
}

// held is what each provider's workers not gone (live) hold now.
func held(live []api.CloudWorker) map[string]holding {
	out := map[string]holding{}
	for _, w := range live {
		h := out[w.Provider]
		h.n, h.cpus = h.n+1, h.cpus+w.CPUs
		out[w.Provider] = h
	}
	return out
}

// endpoint is where a provider's credential is sent.
func endpoint(p api.CloudProvider) string {
	if p.Ubicloud != nil {
		return ubicloud.APIURL(*p.Ubicloud)
	}
	return ""
}

// providerInUse refuses a config that removes a provider, or changes its account (account),
// while a worker record is there (any VM of this server there has one, a bake's too): the loop
// deletes those with the provider's settings and credential, and without them they would run
// on, billed, unseen. It runs in the store's transaction (store.PutCloudConfig).
func (s *Server) providerInUse(old, in api.CloudConfig, live []api.CloudWorker) error {
	held := held(live)
	for _, o := range old.Providers {
		if held[o.Name].n == 0 || sameAccount(in.Providers, o) {
			continue
		}
		return api.E(api.CodeConflict, "turn cloud overflow off, wait until cloud.status shows no worker or bake there, then change it",
			"provider %s still has %d worker(s) or bake VM(s): removing it or changing its kind or account now would leave them running unmanaged",
			o.Name, held[o.Name].n)
	}
	return nil
}

func (s *Server) cloudStatus(c *call) (any, error) {
	keep, err := queryInt(c, "removed", -1)
	if err != nil {
		return nil, err
	}
	st, err := s.cloudStatusOf(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	workers := make([]api.CloudWorker, 0, len(st.Workers))
	for _, w := range st.Workers { // newest first
		if w.State == api.WorkerGone {
			st.Removed++
			if w.GoneAt != nil {
				st.RemovedCost += w.GoneAt.Sub(w.CreatedAt).Hours() * w.CostPerHour
			}
			if keep >= 0 && int64(st.Removed) > keep {
				continue
			}
		}
		workers = append(workers, w)
	}
	st.Workers = workers
	return st, nil
}

func (s *Server) cloudStatusOf(ctx context.Context, org string) (api.CloudStatus, error) {
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return api.CloudStatus{}, err
	}
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return api.CloudStatus{}, err
	}
	cs := s.cloud
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := api.CloudStatus{Enabled: cfg.Enabled, Workers: ws, Decision: cs.decision, LastError: cs.lastErr,
		Notes: slices.Clone(cs.notes), Actions: slices.Clone(cs.actions), BootS: medianBoot(ws).Seconds(), Providers: []api.ProviderStatus{}}
	if !cs.decidedAt.IsZero() {
		out.DecidedAt = new(cs.decidedAt.UTC())
	}
	pol, _ := cloud.ParsePolicy(cfg) // defaults where the config does not parse; cloud.config_put refuses such
	out.WaitExceeds, out.MaxWorkers = api.FormatWait(pol.WaitExceeds), pol.MaxWorkers
	for _, p := range cfg.Providers {
		pp, _ := cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
		ps := api.ProviderStatus{Name: p.Name, Kind: p.Kind, CredentialSet: p.Credential != "",
			IdleTimeout: api.FormatWait(cmp.Or(pp.IdleTimeout, cloud.DefaultIdleTimeout))}
		ps.Sizes, ps.Offered, ps.MaxCPUs = apiSizes(pp.Sizes), apiSizes(cloud.BuiltinSizes(p.Kind)), p.MaxCPUs
		if r := cs.images[p.Name]; r.conn != nil && r.conn == cs.conns[p.Name].p {
			ps.Image = r.image
		}
		for _, w := range out.Workers {
			if w.Provider == p.Name && w.State != api.WorkerGone {
				ps.CPUs += w.CPUs
			}
		}
		if p.Ubicloud != nil {
			ps.Region = cmp.Or(p.Ubicloud.Location, ubicloud.DefaultLocation)
		}
		for i, w := range out.Workers {
			if w.Provider == p.Name {
				out.Workers[i].RemoveAt = removeAt(w, pp, pol)
				if t := cs.heldUntil(w, s.now()); !t.IsZero() {
					out.Workers[i].HeldUntil = new(t.UTC())
				}
			}
		}
		for _, w := range ws {
			if w.Provider == p.Name && w.State != api.WorkerGone {
				ps.Workers++
			}
		}
		if b := cs.bakes[bakeID{provider: p.Name}]; b != nil {
			switch {
			case b.running:
				ps.Bake = fmt.Sprintf("baking %s since %s", b.release, b.since.UTC().Format(time.RFC3339))
			case b.err != "":
				ps.Bake = fmt.Sprintf("image build of %s failed %s", b.release, b.failed.UTC().Format(time.RFC3339))
				ps.BakeError = b.err
			}
		}
		ps.Warm, ps.WarmBoot = cs.warmDisks(p.Name), p.WarmBoot
		if bo, ok := cs.backoff[p.Name]; ok && s.now().Before(bo.until) {
			ps.BackoffUntil, ps.LastError = new(bo.until.UTC()), bo.err
		}
		out.Providers = append(out.Providers, ps)
	}
	return out, nil
}

func (s *Server) cloudBake(c *call) (any, error) {
	var in api.CloudBakeRequest
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, p := range cfg.Providers {
		if p.Name != in.Provider {
			continue
		}
		conn, err := s.cloudConn(org, p)
		if err != nil {
			return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
		}
		if err := s.startBake(ctx, org, p, conn); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "%v", err)
		}
		return s.cloudStatusOf(ctx, org)
	}
	return nil, api.E(api.CodeNotFound, "cloud.config_get", "no provider %q", in.Provider)
}

// cloudWarmBuild builds a project's prepared disk on a provider (startWarm).
func (s *Server) cloudWarmBuild(c *call) (any, error) { return s.cloudWarm(c, s.startWarm) }

// cloudWarmDelete deletes every version of a project's prepared disk on a provider (deleteWarm).
func (s *Server) cloudWarmDelete(c *call) (any, error) { return s.cloudWarm(c, s.deleteWarm) }

// cloudWarm runs do for the provider and project of a CloudWarmRequest, then answers the status.
func (s *Server) cloudWarm(c *call, do func(ctx context.Context, org string, cfg api.CloudConfig, p api.CloudProvider, conn cloud.Provider, project string) error) (any, error) {
	var in api.CloudWarmRequest
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	if in.Project == "" {
		return nil, api.E(api.CodeBadRequest, "", "a project is required")
	}
	ctx, org := c.r.Context(), c.org()
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return nil, err
	}
	p, ok := named(cfg.Providers, in.Provider)
	if !ok {
		return nil, api.E(api.CodeNotFound, "cloud.config_get", "no provider %q", in.Provider)
	}
	conn, err := s.cloudConn(org, p)
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
	}
	if err := do(ctx, org, cfg, p, conn, in.Project); err != nil {
		return nil, err
	}
	return s.cloudStatusOf(ctx, org)
}

func (s *Server) cloudWorkerRemove(c *call) (any, error) {
	var in api.CloudRemoveRequest
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return nil, err
	}
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, w := range ws {
		if w.Name != in.Name || w.State == api.WorkerGone {
			continue
		}
		if w.Bake && s.cloud.endBake(w) {
			return s.cloudStatusOf(ctx, org) // the bake ends: its VM is deleted then, and its record goes
		}
		for _, p := range cfg.Providers {
			if p.Name == w.Provider {
				conn, err := s.cloudConn(org, p)
				if err != nil {
					return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
				}
				// Without force a busy worker drains and goes once its jobs end; with it, its
				// jobs are stopped and requeued.
				// A provider failure leaves it draining with its last_error; the loop retries.
				if _, err := s.retire(ctx, org, conn, w.Name, "removed by "+c.p.Name, in.Force, false); err != nil && !errors.Is(err, errProvider) {
					return nil, err
				}
				return s.cloudStatusOf(ctx, org)
			}
		}
		return nil, api.E(api.CodeBadRequest, "", "worker %s: its provider %s is not configured any more; delete the VM at the provider and run machines.remove", w.Name, w.Provider)
	}
	return nil, api.E(api.CodeNotFound, "cloud.status", "no live cloud worker %q", in.Name)
}

// cloudConn returns the connector of p, made anew when p or its credential changed.
func (s *Server) cloudConn(org string, p api.CloudProvider) (cloud.Provider, error) {
	if p.Credential == "" {
		return nil, errors.New("no credential: put one with cloud.config_put (pitlane cloud credential)")
	}
	b, err := json.Marshal(p) // by value: a pointer's address never counts
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	fp := hex.EncodeToString(sum[:])
	cs := s.cloud
	cs.mu.Lock()
	if c, ok := cs.conns[p.Name]; ok && c.fp == fp {
		cs.mu.Unlock()
		return c.p, nil
	}
	cs.mu.Unlock()
	cred, err := cs.open(org, p.Name, p.Credential)
	if err != nil {
		return nil, err
	}
	conn, err := cloud.New(cloud.Config{Provider: p, Credential: cred, Prefix: cs.prefix, HTTP: cs.http})
	if err != nil {
		return nil, err
	}
	cs.mu.Lock()
	cs.conns[p.Name] = cloudConn{fp, conn}
	cs.warmAt = time.Time{} // its prepared disks are listed anew
	cs.mu.Unlock()
	return conn, nil
}

// runCloud runs the control loop until ctx is done, then stops the background work (a bake
// deletes its VM) and waits for it.
func (s *Server) runCloud(ctx context.Context) {
	t := time.NewTicker(s.cloud.every)
	defer t.Stop()
	defer func() {
		s.cloud.mu.Lock()
		s.cloud.stopping = true // under the lock startBake adds to bg with: none starts after
		s.cloud.mu.Unlock()
		s.cloud.stop()
		s.cloud.bg.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.cloudTick(ctx, api.DefaultOrg); err != nil && ctx.Err() == nil {
				msg := cloud.Scrub(err.Error())
				s.log.Error("cloud", "err", msg)
				s.cloud.mu.Lock()
				s.cloud.lastErr = msg
				s.cloud.mu.Unlock()
			}
		}
	}
}

func (s *Server) decided(why string, notes []string) {
	why = cloud.Scrub(why)
	for i := range notes {
		notes[i] = cloud.Scrub(notes[i])
	}
	s.cloud.mu.Lock()
	defer s.cloud.mu.Unlock()
	if why != s.cloud.decision && strings.Contains(why, "starting") {
		s.log.Info("cloud: " + why)
	}
	s.cloud.decision, s.cloud.decidedAt, s.cloud.notes, s.cloud.lastErr = why, s.now(), notes, ""
}

type liveProvider struct {
	cfg  api.CloudProvider
	pol  cloud.ProviderPolicy
	conn cloud.Provider
	vms  map[string]cloud.Worker // by name, from List this tick
}

// cloudTick is one pass of the control loop for org.
func (s *Server) cloudTick(ctx context.Context, org string) error {
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return err
	}
	now := s.now()
	// Off, the loop still reconciles: it deletes what is left at the providers.
	off := !cfg.Enabled
	s.cloud.mu.Lock()
	quiet := off && now.Before(s.cloud.quietTill)
	if !off {
		s.cloud.quietTill, s.cloud.tidied = time.Time{}, map[string]bool{}
	}
	s.cloud.mu.Unlock()
	if now.Sub(s.cloud.lastPrune) >= time.Hour { // the history of removed workers, on or off, with providers or none
		s.cloud.lastPrune = now
		if err := s.store.PruneCloudWorkers(ctx, org, now.Add(-cloudKeep)); err != nil {
			return err
		}
	}
	if quiet || off && len(cfg.Providers) == 0 {
		s.decided(offWhy, nil)
		return nil
	}
	pol, err := cloud.ParsePolicy(cfg)
	if err != nil && !off {
		return err
	}
	var notes []string
	canJoin := strings.HasPrefix(s.opts.PublicURL, "https://") && s.opts.PublicTLS
	if !canJoin {
		notes = append(notes, "workers join over the public TLS listener: set tls and an https public_url in serve.yaml")
	}
	provs := map[string]*liveProvider{}
	owners := map[string]int{}
	for _, p := range cfg.Providers {
		owners[owner(p)]++
	}
	for _, p := range cfg.Providers {
		if owners[owner(p)] > 1 {
			// A config saved before cloud.config_put refused it: each would take the other's
			// VMs for orphans, so the loop leaves both alone until one is removed.
			notes = append(notes, fmt.Sprintf("provider %s: another provider is the same %s account: the loop leaves both alone; keep one of them (cloud.config_put)", p.Name, p.Kind))
			continue
		}
		lp := &liveProvider{cfg: p}
		if lp.conn, err = s.cloudConn(org, p); err == nil {
			lp.pol, err = cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
		}
		if err == nil {
			var vms []cloud.Worker
			if vms, err = lp.conn.List(ctx); err == nil {
				lp.vms = map[string]cloud.Worker{}
				for _, v := range vms {
					lp.vms[v.Name] = v
				}
			}
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("provider %s: %v", p.Name, err))
			continue
		}
		provs[p.Name] = lp
	}

	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return err
	}
	byWorker, err := s.machinesByWorker(ctx, org)
	if err != nil {
		return err
	}

	// Reconcile the records with the providers and the machines. Every change is a step of the
	// record (store.WorkerStep), which reads it afresh: what this pass read may be old by now.
	owned := map[string]bool{} // provider/VM id, and provider/name of records without one
	for _, w := range ws {
		if w.State == api.WorkerGone {
			continue
		}
		owned[w.Provider+"/"+cmp.Or(w.ID, "name:"+w.Name)] = true
		lp := provs[w.Provider]
		if lp == nil {
			continue // its provider cannot be reached now: left as it is
		}
		if note := s.reconcileWorker(ctx, org, lp, w, byWorker, now); note != "" {
			notes = append(notes, note)
		}
	}
	// Orphans: a VM with this server's prefix that no record owns gets a record of its own,
	// draining, so it counts against the caps until it is deleted like any worker. A bake's VM
	// has a record from before it is made, like a worker's.
	for _, lp := range provs {
		for name, vm := range lp.vms {
			if owned[lp.cfg.Name+"/"+vm.ID] || owned[lp.cfg.Name+"/name:"+name] || vm.State == cloud.StateGone {
				continue
			}
			if note := s.adoptOrphan(ctx, org, lp, vm, "no worker record owns it"); note != "" {
				notes = append(notes, note)
			}
		}
	}
	// What is there now, after this pass's steps.
	if ws, err = s.store.CloudWorkers(ctx, org); err != nil {
		return err
	}
	if byWorker, err = s.machinesByWorker(ctx, org); err != nil {
		return err
	}
	var live []api.CloudWorker
	for _, w := range ws {
		if w.State != api.WorkerGone {
			live = append(live, w)
		}
	}
	s.listWarm(ctx, org, provs) // the prepared disks there, every warmListTTL: for cloud.status and for boots (warmFor)
	// Prepared disks found broken (above, or by an earlier pass) are deleted.
	notes = append(notes, s.dropWarms(ctx, org, provs)...)
	if off {
		return s.cloudOff(ctx, org, provs, live, notes, now)
	}

	// Images: bake one for this release where there is none.
	release := s.opts.Version
	for _, lp := range provs {
		if _, ok := lp.conn.(cloud.Baker); ok {
			if note := s.ensureImage(ctx, lp, release); note != "" {
				notes = append(notes, note)
			}
		}
	}

	// Plan.
	pols := map[string]cloud.ProviderPolicy{}
	for name, lp := range provs {
		pols[name] = lp.pol
	}
	in, err := s.planInput(ctx, org, pol, pols, live, byWorker, now)
	if err != nil {
		return err
	}
	plan := cloud.Decide(in)

	byName := map[string]api.CloudWorker{}
	for _, w := range live {
		byName[w.Name] = w
	}
	for _, d := range plan.Drain {
		if _, err := s.store.CloudWorkerStep(ctx, org, d.Name, store.WorkerStep{Kind: store.StepDrain, Reason: d.Reason}); err != nil {
			notes = append(notes, fmt.Sprintf("draining %s: %v", d.Name, err))
		}
	}
	for _, d := range plan.Delete {
		w := byName[d.Name]
		if lp := provs[w.Provider]; lp != nil {
			if _, err := s.retire(ctx, org, lp.conn, d.Name, cmp.Or(w.Reason, d.Reason), false, false); err != nil {
				notes = append(notes, err.Error())
			}
		}
	}
	for _, st := range plan.Start {
		note, err := s.startWorker(ctx, org, provs[st.Provider], st, in.Queue, release)
		if note != "" {
			notes = append(notes, note)
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("starting a worker on %s: %v", st.Provider, err))
			s.backoffProvider(st.Provider, now, err.Error())
		}
	}
	if len(plan.Start) > 0 {
		s.cloud.mu.Lock()
		s.cloud.lastScale = now
		s.cloud.mu.Unlock()
		notes = append(notes, s.dropWarms(ctx, org, provs)...) // a disk refused just now
	}
	s.decided(plan.Why, notes)
	return nil
}

// planInput is what the planner decides from (cloud.Decide; cloud.Demand for a bake): the
// policy, the providers of pols not backing off (none while workers cannot join), the live
// workers with their room and running classes, and the queue. One reading for both, so that "a
// job waits for a cloud worker" means the same to the loop and to a bake.
func (s *Server) planInput(ctx context.Context, org string, pol cloud.Policy, pols map[string]cloud.ProviderPolicy, live []api.CloudWorker,
	byWorker map[string]api.Machine, now time.Time) (cloud.Input, error) {
	in := cloud.Input{Now: now, Policy: pol}
	canJoin := strings.HasPrefix(s.opts.PublicURL, "https://") && s.opts.PublicTLS
	s.cloud.mu.Lock()
	in.LastScale = s.cloud.lastScale
	for name, pp := range pols {
		if bo, ok := s.cloud.backoff[name]; canJoin && (!ok || !now.Before(bo.until)) {
			in.Providers = append(in.Providers, pp)
		}
	}
	s.cloud.mu.Unlock()
	// Class limits hold on workers too: the planner counts each worker's running jobs per class.
	settings, err := s.store.Settings(ctx, org)
	if err != nil {
		return in, err
	}
	in.Limits = settings.Limits
	classOf := map[string]string{}
	if len(live) > 0 {
		running, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StateRunning}, Limit: allJobs})
		if err != nil {
			return in, err
		}
		for _, j := range running {
			classOf[j.ID] = j.Spec.Cost.Class
		}
	}
	for _, w := range live {
		lw := cloud.LiveWorker{Name: w.Name, Provider: w.Provider, State: w.State, CPUs: w.CPUs, Mem: w.Memory,
			Created: w.CreatedAt, Ending: w.EndsAt != nil, Bake: w.Bake}
		if pp, ok := pols[w.Provider]; ok {
			lw.Labels = pp.Labels
			if i := slices.IndexFunc(pp.Sizes, func(z cloud.Size) bool { return z.Name == w.Size }); i >= 0 {
				lw.Limits = pp.Sizes[i].Limits
			}
		}
		if m, ok := byWorker[w.Name]; ok {
			lw.Jobs, lw.Labels, lw.Limits = len(m.Jobs), m.Labels, m.ClassLimits
			if m.State == sched.Active && w.State == api.WorkerJoined { // else it takes no job: no room
				lw.Free = cloud.Res{CPUs: m.FreeCPUs, Mem: m.FreeMem}
			}
			if silent := now.Sub(m.LastSeen); silent >= store.OnlineWindow {
				lw.Offline = silent // no room for the planner
			}
			for _, id := range m.Jobs {
				if c := classOf[id]; c != "" {
					if lw.Classes == nil {
						lw.Classes = map[string]int{}
					}
					lw.Classes[c]++
				}
			}
		}
		if w.IdleSince != nil {
			lw.IdleSince = *w.IdleSince
		}
		in.Workers = append(in.Workers, lw)
	}
	if len(in.Providers) > 0 || len(in.Workers) > 0 { // else the queue changes nothing
		if in.Queue, err = s.cloudQueue(ctx, org); err != nil {
			return in, err
		}
	}
	return in, nil
}

// cloudQueue is the queue as the planner sees it: each queued job's scheduling cost, labels,
// and whether it is an overflow job (the scheduler's prediction for the org's own machines).
func (s *Server) cloudQueue(ctx context.Context, org string) ([]cloud.Need, error) {
	jobs, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StateQueued}, Limit: allJobs})
	if err != nil {
		return nil, err
	}
	if err := s.store.Annotate(ctx, org, jobs); err != nil {
		return nil, err
	}
	var out []cloud.Need
	for _, j := range jobs {
		if j.CancelReq {
			continue
		}
		n := cloud.Need{ID: j.ID, Project: j.Project, Requires: j.Spec.Requires, Class: j.Spec.Cost.Class, Overflow: j.Overflow, OwnWait: time.Duration(j.OwnWaitS * float64(time.Second)), Exclude: j.InfraExcluded}
		if j.SchedCost != nil {
			n.CPUs, n.Mem = j.SchedCost.CPUs, j.SchedCost.Memory
		} else {
			n.CPUs = j.Spec.Cost.CPUs
			n.Mem, _ = api.ParseSize(j.Spec.Cost.Memory)
		}
		out = append(out, n)
	}
	return out, nil
}

func apiSizes(ss []cloud.Size) []api.CloudSize {
	var out []api.CloudSize
	for _, s := range ss {
		out = append(out, api.CloudSize{Name: s.Name, CPUs: s.CPUs, Memory: api.FormatMem(s.Mem), CostPerHour: s.CostPerHour, Limits: s.Limits})
	}
	return out
}

// removeAt is when the loop removes w if nothing changes: a starting worker that has not
// joined by its boot_timeout, an idle one at its idle_timeout (not before min_lifetime). Nil
// for one that works, drains or is gone, and for a bake's VM.
func removeAt(w api.CloudWorker, pp cloud.ProviderPolicy, pol cloud.Policy) *time.Time {
	var t time.Time
	switch {
	case w.Bake:
		return nil // its bake removes it when it ends
	case w.State == api.WorkerCreating || w.State == api.WorkerStarting:
		t = w.CreatedAt.Add(cmp.Or(pp.BootTimeout, cloud.DefaultBootTimeout))
	case w.State == api.WorkerJoined && w.IdleSince != nil:
		t = w.IdleSince.Add(cmp.Or(pp.IdleTimeout, cloud.DefaultIdleTimeout))
		if until := w.CreatedAt.Add(pol.MinLifetime); t.Before(until) {
			t = until
		}
	default:
		return nil
	}
	return new(t.UTC())
}

// medianBoot is the median creation-to-join time of the latest workers, 0 without any.
func medianBoot(ws []api.CloudWorker) time.Duration {
	var boots []float64
	for _, w := range ws { // newest first
		if w.BootS > 0 && !w.Bake { // a prepared disk's build joins too, from another image
			boots = append(boots, w.BootS)
		}
		if len(boots) == bootSamples {
			break
		}
	}
	if len(boots) == 0 {
		return 0
	}
	slices.Sort(boots)
	return time.Duration(boots[len(boots)/2] * float64(time.Second))
}

func (s *Server) backoffProvider(name string, now time.Time, why string) {
	s.cloud.mu.Lock()
	defer s.cloud.mu.Unlock()
	bo := s.cloud.backoff[name]
	bo.n++
	wait := min(backoffFirst<<min(bo.n-1, 10), backoffMax)
	why = cloud.Scrub(why)
	bo.until, bo.err = now.Add(wait), why
	s.cloud.backoff[name] = bo
	s.log.Warn("cloud: provider backs off", "provider", name, "for", wait, "why", why)
}

// startWorker records a worker, makes its join code and asks the provider for it. It boots from
// a prepared disk of its jobs' project if there is one (warmFor), else from the release image.
// note says why it does not boot from its project's prepared disk, when that is a failure.
func (s *Server) startWorker(ctx context.Context, org string, lp *liveProvider, st cloud.Start, queue []cloud.Need, release string) (note string, err error) {
	now := s.now()
	w := api.CloudWorker{Name: s.cloud.newName("w"), Provider: lp.cfg.Name, Size: st.Size.Name, State: api.WorkerCreating,
		CPUs: st.Size.CPUs, Memory: st.Size.Mem, CostPerHour: st.Size.CostPerHour, CreatedAt: now,
		Reason: fmt.Sprintf("for %d queued jobs", len(st.Jobs)), Jobs: st.Jobs}
	for _, n := range queue {
		if slices.Contains(st.Jobs, n.ID) {
			w.WaitS = max(w.WaitS, n.OwnWait.Seconds())
		}
	}
	w.Image = s.cloud.imageFor(lp.cfg.Name, lp.conn)
	relImage := w.Image
	project, warm, note := s.warmFor(ctx, org, lp, st.Jobs, queue, release)
	if warm.Ref != "" {
		w.Image, w.Warm = warm.Ref, project
	}
	// Marked in flight before the record is there, until the provider's answer is noted: no
	// lookup in between takes a VM not found yet for none.
	s.creating(w.Name, true)
	defer s.creating(w.Name, false)
	// The record first, after the caps are checked against what is there now, in one step: a
	// VM the provider made is never one without a record. Under admit: not while a config
	// change checks the provider.
	s.cloud.admit.Lock()
	err = s.store.CreateCloudWorker(ctx, org, w, func(c api.CloudConfig, live []api.CloudWorker) error {
		return admitWorker(c, live, lp.cfg, st.Size)
	})
	s.cloud.admit.Unlock()
	if err != nil {
		return note, err
	}
	// A delete marks a version before it reads the workers that booted from it, and a version
	// deleted stays barred (deleteWarmVersions, warmDeleted); this worker's record is there now,
	// so a delete begun after warmFor chose the version is seen here, running or done: it boots
	// from the release image instead.
	if w.Warm != "" && s.cloud.warmBarred(w.Provider, w.Image) {
		note = fmt.Sprintf("provider %s: worker %s boots from the release image: the prepared disk of %s it was given is being deleted", w.Provider, w.Name, w.Warm)
		w.Image, w.Warm = relImage, ""
		if _, err := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepNote, Note: func(r *api.CloudWorker) { r.Image, r.Warm = w.Image, w.Warm }}); err != nil {
			return note, err // the record stays creating, with no VM: the loop retires it after creatingGrace
		}
	}
	j, err := s.workerJoin(ctx, org, w.Name, st.Size, lp.pol.Labels, lp.pol.BootTimeout)
	if err != nil {
		return note, err
	}
	spec := func(image string) cloud.WorkerSpec {
		script := cloud.InstallScript(j)
		if image != "" { // a release image or a prepared disk: pitlane and Docker are there
			script = cloud.JoinScript(j)
		}
		return cloud.WorkerSpec{Name: w.Name, Size: w.Size, Image: image, Script: script}
	}
	vm, err := lp.conn.Provision(ctx, spec(w.Image))
	if errors.Is(err, cloud.ErrRefused) && w.Warm != "" {
		// The provider may refuse the prepared disk itself (deleted, or broken). Nothing was
		// made: the same worker once more from the release image. The disk is marked broken
		// only when that is taken (a refusal of both is the provider's own, a quota); the loop
		// deletes it after this pass's starts, once this VM's id is recorded.
		prepared, why := w, cloud.Scrub("the provider refused to boot worker "+w.Name+" from it: "+err.Error())
		w.Image, w.Warm = relImage, ""
		if _, nerr := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepNote, Note: func(r *api.CloudWorker) { r.Image, r.Warm = w.Image, w.Warm }}); nerr != nil {
			err = errors.Join(err, nerr)
		} else if vm, err = lp.conn.Provision(ctx, spec(w.Image)); err == nil {
			s.cloud.warmBrokenBy(org, prepared, warmDrop{cause: dropRefused, reason: why, age: s.now().Sub(w.CreatedAt), bootTimeout: lp.pol.BootTimeout})
		}
	}
	ctx = context.WithoutCancel(ctx) // the answer is noted even when the server stops meanwhile
	switch {
	case errors.Is(err, cloud.ErrRefused):
		// A definite no: there is no VM.
		if _, rerr := s.retire(ctx, org, lp.conn, w.Name, "the provider refused it: "+err.Error(), false, true); rerr != nil {
			return note, errors.Join(err, rerr)
		}
		return note, err
	case err != nil:
		// No clear answer (a timeout): the VM may exist. The record stays, creating: the
		// provider's list shows the VM (it goes on), or a lookup by name says it is not there.
		why, at := cloud.Scrub("the provider's answer was unclear: "+err.Error()), s.now()
		if _, nerr := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepNote, Note: func(w *api.CloudWorker) { w.Reason, w.UnclearAt = why, &at }}); nerr != nil {
			s.log.Warn("cloud: noting an unclear create", "worker", w.Name, "err", nerr)
		}
		return note, err
	}
	data := map[string]any{"worker": w.Name, "provider": w.Provider, "size": w.Size, "image": cmp.Or(w.Image, "stock image (installs at boot)"), "jobs": st.Jobs}
	if w.Warm != "" {
		data["warm"] = w.Warm
	}
	got, err := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepStarted, ID: vm.ID,
		Event: &api.Event{Type: api.EvCloudWorkerStarted, Actor: cloudActor, Data: data}})
	if err != nil && got.State == api.WorkerGone {
		// Removed before the provider answered: the VM it made gets a record of its own and goes.
		if onote := s.adoptOrphan(ctx, org, lp, vm, "made after its worker was removed"); onote != "" {
			return note, errors.New(onote)
		}
		return note, nil
	}
	return note, err
}

// workerJoin makes the one-time join code of the VM of record name, valid until its boot timeout
// (and a slack) for that record only, and what its boot script joins with: the server, its key
// pin, and the machine's name, size and labels.
func (s *Server) workerJoin(ctx context.Context, org, name string, size cloud.Size, labels []string, boot time.Duration) (cloud.Join, error) {
	code := newSecret(api.JoinCodePrefix)
	if err := s.store.CreateWorkerInvite(ctx, org, hashSecret(code), s.now().Add(boot+inviteSlack), name); err != nil {
		return cloud.Join{}, err
	}
	return cloud.Join{Server: strings.TrimRight(s.opts.PublicURL, "/"), Pin: s.opts.ServerPin, Code: code, Name: name,
		CPUs: size.CPUs, Mem: size.Mem, Labels: labels}, nil
}

// newName is a new VM name: the prefix, tag and random letters and digits. Never one a record
// had: gone records keep their names a while.
func (c *cloudState) newName(tag string) string {
	var r [workerNameRand]byte
	rand.Read(r[:])
	const digits = "abcdefghijklmnopqrstuvwxyz0123456789"
	name := []byte(c.prefix + tag)
	for _, b := range r {
		name = append(name, digits[int(b)%len(digits)])
	}
	return string(name)
}

// admitWorker checks a new worker on provider p of size against the config and the workers
// there are now (store.CreateCloudWorker): overflow on, p unchanged, and within max_workers,
// the provider's max_workers and max_cpus.
func admitWorker(c api.CloudConfig, live []api.CloudWorker, p api.CloudProvider, size cloud.Size) error {
	if !c.Enabled {
		return api.E(api.CodeConflict, "", "cloud overflow was turned off")
	}
	q, _ := named(c.Providers, p.Name)
	if !sameAccount(c.Providers, p) || q.Credential != p.Credential {
		return api.E(api.CodeConflict, "", "provider %s changed meanwhile", p.Name)
	}
	pol, err := cloud.ParsePolicy(c)
	if err != nil {
		return err
	}
	pp, err := cloud.ParseProvider(q, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(pp.Sizes, func(z cloud.Size) bool { return z.Name == size.Name && z.CPUs == size.CPUs }) {
		return api.E(api.CodeConflict, "", "provider %s: size %s is not allowed any more", p.Name, size.Name)
	}
	if full := capsFull(live, pol, pp, p.Name, size); full != "" {
		return api.E(api.CodeConflict, "", "%s", full)
	}
	return nil
}

// capsFull says which cap one more VM of size on provider name would go over, given the live
// records (workers and bake VMs alike), or "" when there is room.
func capsFull(live []api.CloudWorker, pol cloud.Policy, pp cloud.ProviderPolicy, name string, size cloud.Size) string {
	h := held(live)[name]
	switch {
	case len(live) >= pol.MaxWorkers:
		return fmt.Sprintf("at max_workers (%d)", pol.MaxWorkers)
	case h.n >= pp.MaxWorkers:
		return fmt.Sprintf("provider %s is at its max_workers (%d)", name, pp.MaxWorkers)
	case pp.MaxCPUs > 0 && h.cpus+size.CPUs > pp.MaxCPUs+1e-9:
		return fmt.Sprintf("provider %s is at its max_cpus (%g of %g vCPUs held; %s needs %g more)", name, h.cpus, pp.MaxCPUs, size.Name, size.CPUs)
	}
	return ""
}

// owner is the account a provider's VMs live in, however it is reached: its kind, and for
// Ubicloud its project (any location, any API URL). Two providers with one owner would each
// take the other's VMs for orphans, so a config has one provider per owner.
func owner(p api.CloudProvider) string {
	if u := p.Ubicloud; u != nil {
		return p.Kind + "|" + u.ProjectID
	}
	return p.Kind
}

// account is what identifies a provider's account: its kind, and for Ubicloud its project,
// location and API endpoint (defaults filled in). The loop deletes a provider's VMs with these,
// so they do not change while a worker is there.
func account(p api.CloudProvider) string {
	if u := p.Ubicloud; u != nil {
		return strings.Join([]string{p.Kind, u.ProjectID, cmp.Or(u.Location, ubicloud.DefaultLocation), ubicloud.APIURL(*u)}, "|")
	}
	return p.Kind
}

// reconcileWorker brings one record in line with its VM and machine; it returns a note when
// something failed.
func (s *Server) reconcileWorker(ctx context.Context, org string, lp *liveProvider, w api.CloudWorker, byWorker map[string]api.Machine, now time.Time) string {
	retire := func(why string, absent bool) string {
		if _, err := s.retire(ctx, org, lp.conn, w.Name, why, false, absent); err != nil {
			return err.Error()
		}
		return ""
	}
	if w.Bake {
		// Its bake deletes it when it ends, within its own time limit (bakeTimeout), not a
		// worker's boot_timeout. A bake that does not run here (the server restarted, or it
		// ended) leaves it to this loop: deleted like any worker, looked up by name when it has
		// no id, its slot held while its create may still land.
		if s.cloud.bakeOwns(w, now) {
			return ""
		}
		why := w.Reason
		if w.State != api.WorkerDraining {
			why = "its bake does not run any more (the server restarted, or its time was up)"
		}
		return retire(why, false)
	}
	if w.State == api.WorkerDraining {
		return retire(w.Reason, false) // its removal goes on, each pass until it is gone
	}
	vm, listed := lp.vms[w.Name]
	if w.ID != "" && listed && vm.ID != w.ID {
		listed = false // another VM of that name: not this record's
	}
	s.cloud.mu.Lock()
	inFlight := s.cloud.creates[w.Name]
	s.cloud.mu.Unlock()
	switch {
	case listed && w.ID == "": // the provider's list confirms it: its id, and creating ends
		var err error
		if w, err = s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepStarted, ID: vm.ID}); err != nil {
			return err.Error()
		}
	case inFlight || w.State == api.WorkerCreating && now.Sub(w.CreatedAt) <= creatingGrace:
		return "" // its create call answers first
	case w.State == api.WorkerCreating:
		return retire("the provider never made it", false) // it holds its slot until unclearHold
	case !listed && now.Sub(w.CreatedAt) > creatingGrace:
		// Not in the listing, which may lag or be partial: its own lookup tells (by name while
		// it has no id: retire holds its slot until unclearHold).
		if w.ID == "" {
			return retire("the provider does not list it", false)
		}
		st, err := lp.conn.Status(ctx, w.ID)
		if err != nil {
			return fmt.Sprintf("worker %s: %s", w.Name, cloud.Scrub(err.Error()))
		}
		if st.State == cloud.StateGone {
			return retire("gone at the provider", true)
		}
		vm, listed = st, true
	}
	if listed && vm.State == cloud.StateFailed {
		s.backoffProvider(w.Provider, now, "worker "+w.Name+" failed at the provider")
		why := "failed at the provider"
		if w.State != api.WorkerJoined { // its prepared disk, if any, may be why: marked here, deleted after the retire
			if d, ok := s.cloud.warmBrokenBy(org, w, warmDrop{cause: dropFailedVM, reason: "worker " + w.Name + " booted from it and failed at the provider before it joined",
				age: now.Sub(w.CreatedAt), bootTimeout: lp.pol.BootTimeout}); ok {
				why += fmt.Sprintf("; prepared disk %s of %s dropped", cmp.Or(d.version, d.ref), d.project)
			}
		}
		return retire(why, false)
	}
	if listed && vm.State == cloud.StateDeleting {
		return retire("being deleted at the provider", false)
	}
	m, joined := byWorker[w.Name]
	switch {
	case w.State == api.WorkerStarting && joined: // joined under an older server: Join does it now
		var err error
		if w, err = s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepJoined}); err != nil {
			return err.Error()
		}
	case w.State == api.WorkerStarting && now.Sub(w.CreatedAt) > lp.pol.BootTimeout:
		s.backoffProvider(w.Provider, now, "worker "+w.Name+" did not join")
		why := fmt.Sprintf("did not join within %s", lp.pol.BootTimeout)
		// Its prepared disk, if any, may be what failed: marked here, and deleted at the provider
		// (dropWarms) once no worker that booted from it is left, this one included.
		if d, ok := s.cloud.warmBrokenBy(org, w, warmDrop{cause: dropBootTimeout, reason: "worker " + w.Name + " booted from it and " + why,
			age: now.Sub(w.CreatedAt), bootTimeout: lp.pol.BootTimeout}); ok {
			why += fmt.Sprintf("; prepared disk %s of %s dropped (it may only have been slow)", cmp.Or(d.version, d.ref), d.project)
		}
		return retire(why, false)
	case w.State == api.WorkerJoined && !joined:
		return retire("its machine was removed", false)
	}
	// Bookkeeping: its end time and idle time.
	was := w
	if listed && vm.EndsAt != nil {
		w.EndsAt = vm.EndsAt
	}
	if joined { // its first job is marked by the lease (store.Claim)
		if len(m.Jobs) > 0 {
			w.IdleSince = nil
		} else if w.IdleSince == nil {
			w.IdleSince = new(now)
		}
	}
	if !reflect.DeepEqual(was, w) {
		if _, err := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepNote, Note: func(r *api.CloudWorker) {
			r.EndsAt, r.IdleSince = w.EndsAt, w.IdleSince
		}}); err != nil {
			return err.Error()
		}
	}
	return ""
}

// adoptOrphan gives a VM of this server that no record owns a record, draining, and removes it
// like a worker: it counts against the caps until it is gone. A record of that name may exist
// (gone): the new one then carries the VM's id in its name.
func (s *Server) adoptOrphan(ctx context.Context, org string, lp *liveProvider, vm cloud.Worker, why string) string {
	name := vm.Name
	w := api.CloudWorker{Name: name, Provider: lp.cfg.Name, ID: vm.ID, Size: vm.Size, State: api.WorkerDraining,
		Reason: "orphan VM: " + why, CreatedAt: s.now(), Bake: strings.HasPrefix(name, s.cloud.prefix+cloud.BakeTag)}
	z := sizeOf(lp.cfg.Kind, vm.Size)
	w.CPUs, w.Memory, w.CostPerHour = z.CPUs, z.Mem, z.CostPerHour
	// Under admit, and only while the provider is still configured as this pass read it: a
	// config change in between checks what it removes itself (providersEmpty).
	same := func(c api.CloudConfig, _ []api.CloudWorker) error {
		if !sameAccount(c.Providers, lp.cfg) {
			return errProviderChanged
		}
		return nil
	}
	s.cloud.admit.Lock()
	err := s.store.CreateCloudWorker(ctx, org, w, same)
	if api.IsCode(err, api.CodeConflict) { // its name is taken by a record gone
		w.Name = vm.Name + "-" + vm.ID
		err = s.store.CreateCloudWorker(ctx, org, w, same)
	}
	s.cloud.admit.Unlock()
	if err != nil {
		return fmt.Sprintf("VM %s: %v", vm.Name, err)
	}
	if _, err := s.retire(ctx, org, lp.conn, w.Name, w.Reason, false, false); err != nil {
		return err.Error()
	}
	return ""
}

// sizeOf is size name of kind, from all the kind offers, not a provider's allowlist: one no
// longer allowed still counts. A size not known counts as the largest.
func sizeOf(kind, name string) cloud.Size {
	sizes := cloud.BuiltinSizes(kind)
	if len(sizes) == 0 {
		return cloud.Size{Name: name}
	}
	if i := slices.IndexFunc(sizes, func(z cloud.Size) bool { return z.Name == name }); i >= 0 {
		return sizes[i]
	}
	z := slices.MaxFunc(sizes, func(a, b cloud.Size) int { return cmp.Compare(a.CPUs, b.CPUs) })
	z.Name = name
	return z
}

// retire removes a worker by the steps of its record (store.WorkerStep): draining (its machine
// takes no new job), then its machine released once it runs no job (with force its jobs are
// requeued first: no lease outlives the VM), then the VM deleted, then gone. A step that cannot
// happen now leaves the worker draining, counted against the caps, and the loop goes on with it
// next pass. absent says the provider definitely has no VM (it refused the create, or a lookup
// found none); a record without a VM id is looked up by name. gone says it is gone.
func (s *Server) retire(ctx context.Context, org string, conn cloud.Provider, name, why string, force, absent bool) (bool, error) {
	w, err := s.store.CloudWorkerStep(ctx, org, name, store.WorkerStep{Kind: store.StepDrain, Reason: cloud.Scrub(why)})
	if err != nil {
		return w.State == api.WorkerGone, ignoreGone(w, err)
	}
	if w.Bake && w.Warm != "" {
		// A prepared disk's build: its one job is cancelled first, so the release below does not
		// requeue it for a machine that goes, and nothing waits for it to end.
		if _, err := s.store.CancelMatching(ctx, org, api.JobFilter{Pin: name}, "its prepared disk's build ended: "+w.Reason, cloudActor); err != nil {
			return false, err
		}
		force = true
	}
	if _, err := s.store.CloudWorkerStep(ctx, org, name, store.WorkerStep{Kind: store.StepRelease, Force: force}); api.IsCode(err, api.CodeBusy) {
		return false, nil // its jobs end first
	} else if err != nil {
		return false, err
	}
	if !absent {
		if done, err := s.deleteVM(ctx, org, conn, w); !done || err != nil {
			return false, err
		}
	}
	hours := s.now().Sub(w.CreatedAt).Hours()
	data := map[string]any{"worker": w.Name, "provider": w.Provider, "size": w.Size, "reason": w.Reason,
		"hours": hours, "cost": hours * w.CostPerHour, "boot_s": w.BootS}
	if w.Bake {
		data["bake"] = true
	}
	_, err = s.store.CloudWorkerStep(ctx, org, name, store.WorkerStep{Kind: store.StepGone, Reason: w.Reason,
		Event: &api.Event{Type: api.EvCloudWorkerRemoved, Actor: cloudActor, Data: data}})
	return err == nil || w.State == api.WorkerGone, ignoreGone(w, err)
}

// deleteVM deletes the VM of draining worker w at the provider. done says the provider
// confirms there is none (a delete still running is no proof: the VM is billed until it ends).
// A record without a VM id is looked up by name, and while its create may still land
// (unclearHold) a VM not found holds its slot.
func (s *Server) deleteVM(ctx context.Context, org string, conn cloud.Provider, w api.CloudWorker) (bool, error) {
	var vm cloud.Worker
	var err error
	id := w.ID
	if id == "" {
		vm, err = conn.Status(ctx, w.Name)
		if err != nil {
			return false, s.providerFailed(ctx, org, w.Name, fmt.Errorf("looking up %s: %s", w.Name, cloud.Scrub(err.Error())))
		}
		if vm.State == cloud.StateGone {
			s.cloud.mu.Lock()
			until := s.cloud.heldUntil(w, s.now())
			s.cloud.mu.Unlock()
			if s.now().Before(until) {
				return false, nil // it may still appear
			}
			return true, nil
		}
		id = vm.ID
		if _, err := s.store.CloudWorkerStep(ctx, org, w.Name, store.WorkerStep{Kind: store.StepStarted, ID: id}); err != nil {
			return false, ignoreGone(w, err)
		}
	} else {
		vm, err = conn.Status(ctx, id)
	}
	if err == nil && vm.State != cloud.StateGone && vm.State != cloud.StateDeleting {
		if err = conn.Destroy(ctx, id); err == nil {
			s.act(fmt.Sprintf("deleting worker %s on %s: %s", w.Name, w.Provider, w.Reason))
			vm, err = conn.Status(ctx, id)
		}
	}
	switch {
	case err != nil:
		return false, s.providerFailed(ctx, org, w.Name, fmt.Errorf("deleting %s: %s", w.Name, cloud.Scrub(err.Error())))
	case vm.State != cloud.StateGone:
		return false, nil // being deleted: the next pass looks again
	}
	return true, nil
}

// heldUntil is when a worker without a confirmed VM id stops holding its slot: unclearHold after
// its create, an unclear answer or this server's start, whichever is last, and not while its
// create call runs. Zero for a worker with an id. mu is held.
func (c *cloudState) heldUntil(w api.CloudWorker, now time.Time) time.Time {
	if w.ID != "" || w.State == api.WorkerGone {
		return time.Time{}
	}
	if c.creates[w.Name] {
		return now.Add(unclearHold)
	}
	since := w.CreatedAt
	for _, t := range []*time.Time{&c.started, w.UnclearAt} {
		if t != nil && t.After(since) {
			since = *t
		}
	}
	return since.Add(unclearHold)
}

// creating notes whether w's create call runs.
func (s *Server) creating(w string, running bool) {
	s.cloud.mu.Lock()
	defer s.cloud.mu.Unlock()
	if running {
		s.cloud.creates[w] = true
	} else {
		delete(s.cloud.creates, w)
	}
}

// errProviderChanged refuses an orphan's record: its provider's config changed during the pass.
var errProviderChanged = errors.New("its provider's config changed meanwhile")

// errProvider marks a failed lookup or delete at the provider: the worker stays draining, with
// the error as its last_error, and the loop tries again each pass.
var errProvider = errors.New("the provider failed")

// providerFailed notes err on the draining worker and returns it marked errProvider.
func (s *Server) providerFailed(ctx context.Context, org, name string, err error) error {
	msg := err.Error()
	if _, nerr := s.store.CloudWorkerStep(context.WithoutCancel(ctx), org, name, store.WorkerStep{Kind: store.StepNote,
		Note: func(w *api.CloudWorker) { w.LastError = msg }}); nerr != nil {
		s.log.Warn("cloud: noting a provider error", "worker", name, "err", nerr)
	}
	return fmt.Errorf("%w: %s", errProvider, msg)
}

// ignoreGone drops a step's refusal on a record that is gone already: another step removed it.
func ignoreGone(w api.CloudWorker, err error) error {
	if w.State == api.WorkerGone && api.IsCode(err, api.CodeConflict) {
		return nil
	}
	return err
}

const offWhy = "off (cloud.config_put enabled: true turns it on)"

// cloudOff winds down while cloud overflow is off: a worker without jobs is deleted, one with
// jobs drained and deleted once they end, a bake's VM once its bake ends; with nothing left, each
// provider's own resources go (Tidier), and the loop looks again only every few minutes.
func (s *Server) cloudOff(ctx context.Context, org string, provs map[string]*liveProvider, live []api.CloudWorker, notes []string, now time.Time) error {
	left := 0
	var bakes []api.CloudWorker
	for _, w := range live {
		lp := provs[w.Provider]
		if lp == nil {
			left++
			continue
		}
		if w.Bake && s.cloud.bakeOwns(w, now) {
			bakes = append(bakes, w) // its bake deletes it when it ends
			continue
		}
		why := "cloud overflow is off"
		if w.Bake {
			why = cmp.Or(w.Reason, why) // why its bake ended
		}
		// Drained, deleted once what it runs has ended.
		if gone, err := s.retire(ctx, org, lp.conn, w.Name, why, false, false); err != nil || !gone {
			if err != nil {
				notes = append(notes, err.Error())
			}
			left++
		}
	}
	if h := s.cloud.offCounted; h != nil {
		h() // tests: a bake may end right here
	}
	if left+len(bakes) > 0 {
		why := fmt.Sprintf("off: %d workers finish their jobs, then are deleted", left)
		switch {
		case len(bakes) == 1 && left == 0:
			why = "off: 1 image build is running, its VM is deleted when it ends"
		case len(bakes) > 0:
			why = fmt.Sprintf("off: %d image build(s) running, their VMs deleted when they end; %d other VMs to delete", len(bakes), left)
		}
		if left == 0 && len(notes) == 0 {
			// Only bakes, which end on their own: no pass until one ends (runBake wakes the
			// loop) or a while has passed, to see one past its time. Each is checked again
			// under the lock: one that ended meanwhile has woken the loop, which stays awake.
			s.cloud.mu.Lock()
			running := true
			for _, w := range bakes {
				running = running && s.cloud.bakeOf(w) != nil
			}
			if running {
				s.cloud.quietTill = now.Add(offQuiet)
			}
			s.cloud.mu.Unlock()
		}
		s.decided(why, notes)
		return nil
	}
	clean := len(provs) > 0
	for _, lp := range provs {
		if len(lp.vms) > 0 {
			clean = false // deleted this pass: tidy once the provider shows them gone
			continue
		}
		t, ok := lp.conn.(cloud.Tidier)
		if !ok {
			continue
		}
		if busy, err := s.tidy(ctx, org, lp, t); err != nil {
			notes, clean = append(notes, fmt.Sprintf("provider %s: %v", lp.cfg.Name, err)), false
		} else if busy {
			clean = false
		}
	}
	if clean && len(notes) == 0 {
		s.cloud.mu.Lock()
		s.cloud.quietTill = now.Add(offQuiet)
		s.cloud.mu.Unlock()
	}
	s.decided(offWhy, notes)
	return nil
}

// tidy deletes the provider's own resources (Tidier) once while off. Under admit, so no record
// (a bake's) is made meanwhile, and only while no record there is live: a bake uses the network.
// busy says a record is. Its mark is set under admit too: a bake that starts after it clears it
// (startBake), and the next pass tidies again.
func (s *Server) tidy(ctx context.Context, org string, lp *liveProvider, t cloud.Tidier) (busy bool, err error) {
	cs := s.cloud
	cs.admit.Lock()
	defer cs.admit.Unlock()
	cs.mu.Lock()
	done := cs.tidied[lp.cfg.Name]
	cs.mu.Unlock()
	if done {
		return false, nil
	}
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(ws, func(w api.CloudWorker) bool { return w.Provider == lp.cfg.Name && w.State != api.WorkerGone }) {
		return true, nil
	}
	gone, err := t.Tidy(ctx)
	for _, g := range gone {
		s.act(fmt.Sprintf("deleted %s on %s: cloud overflow is off and no worker is left", g, lp.cfg.Name))
	}
	if err != nil {
		return false, err
	}
	cs.mu.Lock()
	cs.tidied[lp.cfg.Name] = true
	cs.mu.Unlock()
	return false, nil
}

// act records something the loop did at a provider for cloud.status, and logs it.
func (s *Server) act(text string) {
	text = cloud.Scrub(text)
	s.log.Info("cloud: " + text)
	s.cloud.mu.Lock()
	defer s.cloud.mu.Unlock()
	s.cloud.actions = append(s.cloud.actions, api.CloudAction{At: s.now().UTC(), Text: text})
	if n := len(s.cloud.actions); n > maxActions {
		s.cloud.actions = slices.Clone(s.cloud.actions[n-maxActions:])
	}
}

// machinesByWorker is the org's cloud workers' machines by worker name.
func (s *Server) machinesByWorker(ctx context.Context, org string) (map[string]api.Machine, error) {
	ms, err := s.store.Machines(ctx, org)
	if err != nil {
		return nil, err
	}
	out := map[string]api.Machine{}
	for _, m := range ms {
		if m.CloudWorker != "" {
			out[m.CloudWorker] = m
		}
	}
	return out, nil
}

// readyImage is a provider's image for a release; the image string is the provider's own. It
// holds for the connector it was found or baked with only: a config change (another account,
// image name or location) makes a new connector, and the image is looked up again.
type readyImage struct {
	release, image string
	conn           cloud.Provider
}

// runningOn is the bake that runs on provider in this process, or nil; mu is held.
func (c *cloudState) runningOn(provider string) *bake {
	for _, b := range c.bakes {
		if b.running && b.provider == provider {
			return b
		}
	}
	return nil
}

// bakeOwns is whether w is the VM of a bake that runs in this process, within its time limit:
// the loop leaves it to that bake. Past the limit the loop removes it, and ends the bake.
func (c *cloudState) bakeOwns(w api.CloudWorker, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.bakeOf(w)
	if b == nil || now.After(w.CreatedAt.Add(b.limit+creatingGrace)) {
		// Past its limit the bake's context has ended it; a connector that is still not back
		// is ended again, and the loop removes the VM.
		if b != nil {
			b.cancel(nil)
		}
		return false
	}
	return true
}

// bakeOf is the bake running here whose VM w is, or nil. mu held.
func (c *cloudState) bakeOf(w api.CloudWorker) *bake {
	if b := c.runningOn(w.Provider); b != nil && b.worker == w.Name {
		return b
	}
	return nil
}

// endBake ends the bake whose VM w is, if it runs here: its VM is deleted then. It says whether
// one did.
func (c *cloudState) endBake(w api.CloudWorker) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.bakeOf(w)
	if b != nil {
		b.cancel(nil)
	}
	return b != nil
}

// imageFor is the ready image of the provider's connector conn, "" while none is known.
func (c *cloudState) imageFor(provider string, conn cloud.Provider) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.images[provider]; r.conn == conn {
		return r.image
	}
	return ""
}

// ensureImage keeps the provider's ready image for release known. It bakes none: an admin does
// (startBake). It says why workers install at boot, when a bake for this release failed.
func (s *Server) ensureImage(ctx context.Context, lp *liveProvider, release string) string {
	s.cloud.mu.Lock()
	ready := s.cloud.images[lp.cfg.Name]
	var failed string // the last bake of this release's image here failed so
	if b := s.cloud.bakes[bakeID{provider: lp.cfg.Name}]; b != nil && b.conn == lp.conn && b.release == release {
		failed = b.err
	}
	s.cloud.mu.Unlock()
	if ready.release == release && ready.image != "" && ready.conn == lp.conn {
		return ""
	}
	if failed != "" {
		return fmt.Sprintf("provider %s: workers install at boot (slower): the last bake failed (%s)", lp.cfg.Name, failed)
	}
	img, err := lp.conn.(cloud.Baker).Image(ctx, release)
	if err != nil {
		return fmt.Sprintf("provider %s: image: %v", lp.cfg.Name, err)
	}
	s.cloud.mu.Lock()
	s.cloud.images[lp.cfg.Name] = readyImage{release, img, lp.conn}
	s.cloud.mu.Unlock()
	return ""
}

// startBake bakes the provider's image for the server's release in the background. Its VM is
// recorded first, like a worker's, and counted against the caps until it is gone.
func (s *Server) startBake(ctx context.Context, org string, p api.CloudProvider, conn cloud.Provider) error {
	baker, ok := conn.(cloud.Baker)
	if !ok {
		return fmt.Errorf("provider %s cannot bake images", p.Name)
	}
	release := s.opts.Version
	if err := s.canBake(release); err != nil {
		return err
	}
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		if s.releaseFile(release, f) == "" {
			return fmt.Errorf("the downloads dir lacks %s of %s (pitlane release fetch)", f, release)
		}
	}
	size := sizeOf(p.Kind, baker.BakeSize())
	b := &bake{provider: p.Name, release: release, limit: bakeTimeout, conn: conn, made: "image"}
	b.finish = func(_ context.Context, img string, err error, _ map[string]any) {
		cs := s.cloud
		cs.mu.Lock()
		defer cs.mu.Unlock()
		if err == nil && cs.conns[p.Name].p == conn { // else the config changed meanwhile: looked up anew
			cs.images[p.Name] = readyImage{release, img, conn}
		}
	}
	w := api.CloudWorker{Reason: "image build of " + release}
	bctx, err := s.beginBake(ctx, org, p, b, &w, size)
	if errors.Is(err, errBaking) {
		return nil // it runs already
	}
	if err != nil {
		return err
	}
	script := cloud.BakeScript(strings.TrimRight(s.opts.PublicURL, "/"), s.opts.ServerPin, release)
	go s.runBake(bctx, org, b, w, func(ctx context.Context, started func(string)) (string, error) {
		return baker.Bake(ctx, w.Name, release, script, started)
	})
	return nil
}

// canBake refuses a bake the server cannot serve: its VM downloads the release from the
// server's https public_url, or joins there.
func (s *Server) canBake(release string) error {
	if !api.IsReleaseVersion(release) {
		return fmt.Errorf("server version %q is no release: only a release's downloads can be baked", release)
	}
	if !strings.HasPrefix(s.opts.PublicURL, "https://") {
		return errors.New("baking downloads from the server's https public_url, which is not set")
	}
	return nil
}

// errBaking is beginBake's answer when the same image is baked already.
var errBaking = errors.New("the bake runs already")

// beginBake records bake b's VM (w, named here) of size on provider p and registers b, before
// any provider call; the caller then runs it (runBake) under the context returned. While
// overflow is on, it starts only if no job waits for a cloud worker now (bakeRoom). The record is
// checked against the config and the caps in one step, as a worker's: a VM the provider made is
// never one without a record, and a bake never takes the caps past a limit.
func (s *Server) beginBake(ctx context.Context, org string, p api.CloudProvider, b *bake, w *api.CloudWorker, size cloud.Size) (context.Context, error) {
	cs := s.cloud
	cs.admit.Lock() // one at a time with config changes, other records and the network's tidy
	defer cs.admit.Unlock()
	if err := s.bakeRoom(ctx, org); err != nil {
		return nil, err
	}
	now := s.now()
	id := bakeID{p.Name, b.project}
	w.Name, w.Provider, w.Size, w.State, w.Bake = cs.newName(cloud.BakeTag), p.Name, size.Name, api.WorkerCreating, true
	w.CPUs, w.Memory, w.CostPerHour, w.CreatedAt = size.CPUs, size.Mem, size.CostPerHour, now
	// The bake is registered before its record is written, as a worker's create is: a pass of
	// the loop that reads the record leaves it to the bake, and a lookup proves nothing.
	cs.mu.Lock()
	if cs.stopping {
		cs.mu.Unlock()
		return nil, api.E(api.CodeBadRequest, "", "the server is stopping")
	}
	if r := cs.runningOn(p.Name); r != nil {
		cs.mu.Unlock()
		if r.project == "" && b.project == "" {
			return nil, errBaking
		}
		return nil, oneBuild(p.Name, r)
	}
	prev := cs.bakes[id]
	tctx, stop := context.WithTimeout(cs.life, b.limit)
	bctx, cancel := context.WithCancelCause(tctx)
	b.worker, b.since, b.running = w.Name, now, true
	b.cancel = func(cause error) { cancel(cause); stop() }
	cs.bakes[id], cs.creates[w.Name] = b, true
	cs.mu.Unlock()
	undo := func() {
		cs.mu.Lock()
		if cs.bakes[id] == b {
			cs.bakes[id] = prev
			if prev == nil {
				delete(cs.bakes, id)
			}
		}
		delete(cs.creates, w.Name)
		cs.mu.Unlock()
		b.cancel(nil)
	}
	if err := s.store.CreateCloudWorker(ctx, org, *w, func(c api.CloudConfig, live []api.CloudWorker) error {
		return admitBake(c, live, p, size)
	}); err != nil {
		undo()
		return nil, err
	}
	cs.mu.Lock()
	if cs.stopping { // again, under the lock bg is added to with
		cs.mu.Unlock()
		undo()
		if _, err := s.retire(context.WithoutCancel(ctx), org, b.conn, w.Name, "the server stopped before the bake started", false, true); err != nil {
			s.log.Warn("cloud: removing a bake's record", "worker", w.Name, "err", err)
		}
		return nil, api.E(api.CodeBadRequest, "", "the server is stopping")
	}
	cs.tidied[p.Name] = false  // a bake makes the network anew: tidy again once it is gone
	cs.quietTill = time.Time{} // the loop follows its record from the next pass
	cs.bg.Add(1)
	cs.mu.Unlock()
	return bctx, nil
}

// oneBuild refuses a build on provider while r builds there: one at a time.
func oneBuild(provider string, r *bake) error {
	return api.E(api.CodeBadRequest, "", "provider %s builds %s now (since %s): one build at a time", provider, r.what(), r.since.UTC().Format(time.RFC3339))
}

// providerPolicies are cfg's policy and its providers' policies by name (those that parse).
func providerPolicies(cfg api.CloudConfig) (cloud.Policy, map[string]cloud.ProviderPolicy, error) {
	pol, err := cloud.ParsePolicy(cfg)
	if err != nil {
		return pol, nil, err
	}
	pols := map[string]cloud.ProviderPolicy{}
	for _, p := range cfg.Providers {
		if pp, err := cloud.ParseProvider(p, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers); err == nil {
			pols[p.Name] = pp
		}
	}
	return pol, pols, nil
}

// bakeRoom refuses a bake while overflow is on and jobs wait for a cloud worker now, by the
// loop's own reading (planInput, cloud.Demand): the bake's VM would hold a slot they need. Read
// afresh each time: a job queued a moment ago wins. Under admit when it counts (beginBake), so
// the config does not change meanwhile.
func (s *Server) bakeRoom(ctx context.Context, org string) error {
	cfg, err := s.store.CloudConfig(ctx, org)
	if err != nil || !cfg.Enabled {
		return err
	}
	pol, pols, err := providerPolicies(cfg)
	if err != nil {
		return err
	}
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return err
	}
	live := slices.DeleteFunc(ws, func(w api.CloudWorker) bool { return w.State == api.WorkerGone })
	byWorker, err := s.machinesByWorker(ctx, org)
	if err != nil {
		return err
	}
	in, err := s.planInput(ctx, org, pol, pols, live, byWorker, s.now())
	if err != nil {
		return err
	}
	if n := len(cloud.Demand(in)); n > 0 {
		return api.E(api.CodeBadRequest, "", "cloud overflow is on and %d queued job(s) wait for a cloud worker: bake once none waits, or while overflow is off", n)
	}
	return nil
}

// admitBake checks a bake's VM against the config and the records there are now
// (store.CreateCloudWorker): p unchanged, and room in max_workers, the provider's max_workers
// and max_cpus, which count a bake's VM like a worker.
func admitBake(c api.CloudConfig, live []api.CloudWorker, p api.CloudProvider, size cloud.Size) error {
	q, _ := named(c.Providers, p.Name)
	if !sameAccount(c.Providers, p) || q.Credential != p.Credential {
		return api.E(api.CodeBadRequest, "", "provider %s changed meanwhile", p.Name)
	}
	pol, err := cloud.ParsePolicy(c)
	if err != nil {
		return api.E(api.CodeBadRequest, "", "%v", err)
	}
	pp, err := cloud.ParseProvider(q, cloud.BuiltinSizes(p.Kind), pol.MaxWorkers)
	if err != nil {
		return api.E(api.CodeBadRequest, "", "%v", err)
	}
	if full := capsFull(live, pol, pp, p.Name, size); full != "" {
		return api.E(api.CodeBadRequest, "", "a bake's VM counts like a worker, and %s: raise that cap, or wait until cloud.status shows the VMs there gone", full)
	}
	return nil
}

// runBake runs bake b with its VM's record w until it ends (build: the connector's Bake or
// BakeWarm), then removes the VM by the record's steps (retire): on to gone once the provider
// confirms it is not there, else left draining for the loop, which retries each pass. Then b's
// finish takes the result.
func (s *Server) runBake(ctx context.Context, org string, b *bake, w api.CloudWorker, build func(ctx context.Context, started func(id string)) (string, error)) {
	cs := s.cloud
	defer cs.bg.Done()
	defer b.cancel(nil)
	provider := w.Provider
	s.log.Info("cloud: baking "+b.what(), "provider", provider, "release", b.release, "vm", w.Name)
	var started atomic.Bool
	img, err := build(ctx, func(id string) {
		started.Store(true)
		// From here a restart finds the VM by its id.
		if _, err := s.store.CloudWorkerStep(context.WithoutCancel(ctx), org, w.Name, store.WorkerStep{Kind: store.StepStarted, ID: id}); err != nil {
			s.log.Warn("cloud: recording a bake's VM", "worker", w.Name, "err", err)
		}
	})
	b.cancel(nil) // a prepared disk's watch of its machine ends with the build
	b.watch.Wait()
	// The rest is bounded on its own: the bake's time may be up, or the server stopping.
	end, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done, msg, absent := "image build done: "+b.made+" "+img, "", false
	if err != nil {
		msg = err.Error()
		if c := context.Cause(ctx); c != nil && !errors.Is(c, context.Canceled) && !errors.Is(c, context.DeadlineExceeded) {
			msg = c.Error() // why its watch ended it (a prepared disk's build)
		}
		msg = cloud.Scrub(msg)
		done = "image build failed: " + msg
		// No VM id and a definite no: nothing was made. No id and no clear answer: the VM may
		// still appear, so its record holds its slot a while (heldUntil), looked up by name.
		absent = !started.Load() && errors.Is(err, cloud.ErrRefused)
		unclear := !started.Load() && !absent
		cleanup := errors.Is(err, cloud.ErrCleanup)
		if unclear || cleanup {
			at := s.now()
			if _, nerr := s.store.CloudWorkerStep(end, org, w.Name, store.WorkerStep{Kind: store.StepNote, Note: func(r *api.CloudWorker) {
				if unclear {
					r.UnclearAt = &at
				}
				if cleanup {
					r.LastError = msg
				}
			}}); nerr != nil {
				s.log.Warn("cloud: noting a bake's end", "worker", w.Name, "err", nerr)
			}
		}
	}
	// Draining before the loop may take it over: it then keeps this reason.
	if _, derr := s.store.CloudWorkerStep(end, org, w.Name, store.WorkerStep{Kind: store.StepDrain, Reason: cloud.Scrub(done)}); derr != nil {
		s.log.Warn("cloud: draining a bake's VM", "worker", w.Name, "err", derr)
	}
	cs.mu.Lock()
	b.running = false
	delete(cs.creates, w.Name)
	cs.quietTill = time.Time{} // the loop follows the record from the next pass
	data := map[string]any{"provider": provider, "release": b.release, "s": s.now().Sub(b.since).Seconds(), "worker": w.Name}
	if err != nil {
		b.err, b.failed = msg, s.now()
		data["error"] = b.err
	} else {
		data["image"] = img
	}
	cs.mu.Unlock()
	if err != nil {
		s.log.Error("cloud: bake failed", "provider", provider, "what", b.what(), "err", msg)
	} else {
		s.log.Info("cloud: bake ready", "provider", provider, "what", b.what(), "image", img)
	}
	if _, rerr := s.retire(end, org, b.conn, w.Name, done, false, absent); rerr != nil {
		s.log.Warn("cloud: deleting a bake's VM (the loop retries)", "worker", w.Name, "err", cloud.Scrub(rerr.Error()))
	}
	if b.finish != nil {
		b.finish(end, img, err, data)
	}
	if err := s.store.CloudEvent(end, api.Event{Org: org, Type: api.EvCloudBaked, Actor: cloudActor, Data: data}); err != nil {
		s.log.Error("cloud: recording the bake", "err", err)
	}
}
