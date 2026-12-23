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
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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
	cloudEvery     = 15 * time.Second
	cloudKeep      = 7 * 24 * time.Hour // gone workers stay listed this long
	bakeTimeout    = 45 * time.Minute
	bakeRetry      = time.Hour       // after a failed bake
	offQuiet       = 5 * time.Minute // off with nothing left: how often the loop still checks
	maxActions     = 20
	creatingGrace  = 2 * time.Minute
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
	bakes     map[string]*bake
	images    map[string]readyImage // provider -> its ready image
	lastScale time.Time
	lastPrune time.Time // only the loop's goroutine uses it
	decision  string
	decidedAt time.Time
	lastErr   string
	notes     []string
	bg        sync.WaitGroup
	every     time.Duration
	actions   []api.CloudAction
	stopping  bool            // set before shutdown waits for bg: no bake starts then
	tidied    map[string]bool // providers whose own resources Tidy deleted while off
	vms       map[string]int  // provider -> this server's VMs there at its last listing
	quietTill time.Time       // off and nothing left: the next reconcile then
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

type bake struct {
	release string
	since   time.Time
	running bool
	err     string
	failed  time.Time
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
	return &cloudState{gcm: gcm, prefix: "pitlane-" + hex.EncodeToString(sum[:3]) + "-",
		conns: map[string]cloudConn{}, backoff: map[string]backoff{}, bakes: map[string]*bake{}, images: map[string]readyImage{},
		tidied: map[string]bool{}, vms: map[string]int{}, every: cloudEvery, life: life, stop: stop}, nil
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
	old, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return nil, err
	}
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
		if p.Credential == "" {
			for _, o := range old.Providers {
				// Write-only: an empty one keeps the stored one, but only for the same endpoint:
				// a token is never sent anywhere but where it was put for.
				if o.Name == p.Name && o.Kind == p.Kind && endpoint(o) == endpoint(*p) {
					p.Credential = o.Credential
				}
			}
		} else if p.Credential, err = s.cloud.seal(org, p.Name, strings.TrimSpace(p.Credential)); err != nil {
			return nil, err
		}
	}
	if in.Providers == nil {
		in.Providers = []api.CloudProvider{}
	}
	if err := s.keepsInUse(ctx, org, old, in); err != nil {
		return nil, err
	}
	if err := s.store.PutCloudConfig(ctx, org, in, c.p.Name); err != nil {
		return nil, err
	}
	return redact(in), nil
}

// endpoint is where a provider's credential is sent.
func endpoint(p api.CloudProvider) string {
	if p.Ubicloud != nil {
		return cmp.Or(strings.TrimRight(p.Ubicloud.APIURL, "/"), ubicloud.DefaultAPIURL)
	}
	return ""
}

// keepsInUse refuses a config that removes a provider, or changes its kind or account settings,
// while it still has workers, VMs or a bake there: the loop deletes those with the provider's
// settings and credential, and without them they would run on, billed, unseen.
func (s *Server) keepsInUse(ctx context.Context, org string, old, in api.CloudConfig) error {
	ws, err := s.store.CloudWorkers(ctx, org)
	if err != nil {
		return err
	}
	for _, o := range old.Providers {
		s.cloud.mu.Lock()
		vms := s.cloud.vms[o.Name]
		b := s.cloud.bakes[o.Name]
		baking := b != nil && b.running
		s.cloud.mu.Unlock()
		workers := 0
		for _, w := range ws {
			if w.Provider == o.Name && w.State != api.WorkerGone {
				workers++
			}
		}
		if vms == 0 && workers == 0 && !baking {
			continue
		}
		i := slices.IndexFunc(in.Providers, func(p api.CloudProvider) bool { return p.Name == o.Name })
		if i >= 0 && in.Providers[i].Kind == o.Kind && reflect.DeepEqual(in.Providers[i].Ubicloud, o.Ubicloud) {
			continue
		}
		return api.E(api.CodeConflict, "turn cloud overflow off, wait until cloud.status shows no worker or bake there, then change it",
			"provider %s still has %d worker(s), %d VM(s)%s: removing it or changing its kind or account settings now would leave them running unmanaged",
			o.Name, workers, vms, map[bool]string{true: " and a bake", false: ""}[baking])
	}
	return nil
}

func (s *Server) cloudStatus(c *call) (any, error) {
	return s.cloudStatusOf(c.r.Context(), c.org())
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
			}
		}
		for _, w := range ws {
			if w.Provider == p.Name && w.State != api.WorkerGone {
				ps.Workers++
			}
		}
		if b := cs.bakes[p.Name]; b != nil {
			switch {
			case b.running:
				ps.Bake = fmt.Sprintf("baking %s since %s", b.release, b.since.UTC().Format(time.RFC3339))
			case b.err != "":
				ps.Bake = fmt.Sprintf("bake of %s failed %s", b.release, b.failed.UTC().Format(time.RFC3339))
				ps.BakeError = b.err
			}
		}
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
		if err := s.startBake(org, p.Name, conn, true); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "%v", err)
		}
		return s.cloudStatusOf(ctx, org)
	}
	return nil, api.E(api.CodeNotFound, "cloud.config_get", "no provider %q", in.Provider)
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
		for _, p := range cfg.Providers {
			if p.Name == w.Provider {
				conn, err := s.cloudConn(org, p)
				if err != nil {
					return nil, api.E(api.CodeBadRequest, "", "provider %s: %v", p.Name, err)
				}
				// Without force a busy worker drains and goes once its jobs end; with it, its
				// jobs are stopped and requeued.
				if _, _, err := s.retire(ctx, org, conn, w, "removed by "+c.p.Name, in.Force); err != nil {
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
	sum := sha256.Sum256([]byte(fmt.Sprintf("%+v", p)))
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
	conn, err := cloud.New(cloud.Config{Provider: p, Credential: cred, Prefix: cs.prefix})
	if err != nil {
		return nil, err
	}
	cs.mu.Lock()
	cs.conns[p.Name] = cloudConn{fp, conn}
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
	for _, p := range cfg.Providers {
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

	// Reconcile the records with the providers and the machines.
	known := map[string]bool{}
	var live []api.CloudWorker
	// stuck is set when a worker or VM that should go could not be deleted: it still runs and
	// costs, so nothing new starts this pass.
	stuck := false
	retireLive := func(lp *liveProvider, w api.CloudWorker, why string) {
		w, gone, err := s.retire(ctx, org, lp.conn, w, why, false)
		if err != nil {
			notes, stuck = append(notes, err.Error()), true
		}
		if !gone {
			live = append(live, w)
		}
	}
	for _, w := range ws {
		if w.State == api.WorkerGone {
			continue
		}
		known[w.Name] = true
		was := w
		lp := provs[w.Provider]
		if lp == nil {
			live = append(live, w) // its provider cannot be reached now: leave it be
			continue
		}
		vm, exists := lp.vms[w.Name]
		m, joined := byWorker[w.Name]
		var ev *api.Event
		switch {
		case w.State == api.WorkerCreating && exists:
			w.ID, w.State = vm.ID, api.WorkerStarting
		case w.State == api.WorkerCreating && now.Sub(w.CreatedAt) > creatingGrace:
			s.goneWorker(ctx, org, w, "the provider never made it")
			continue
		case w.State == api.WorkerCreating:
		case !exists && now.Sub(w.CreatedAt) > creatingGrace:
			s.dropMachine(ctx, org, w.Name, byWorker)
			s.goneWorker(ctx, org, w, "gone at the provider")
			continue
		case exists && vm.State == cloud.StateFailed:
			retireLive(lp, w, "failed at the provider")
			s.backoffProvider(w.Provider, now, "worker "+w.Name+" failed at the provider")
			continue
		}
		if exists && vm.EndsAt != nil {
			w.EndsAt = vm.EndsAt
		}
		switch {
		case w.State == api.WorkerStarting && joined:
			w.State = api.WorkerJoined
			if w.JoinedAt == nil { // the store records it at the join; older records lack it
				w.JoinedAt = new(now)
			}
			w.BootS = w.JoinedAt.Sub(w.CreatedAt).Seconds()
			ev = &api.Event{Type: api.EvCloudWorkerJoined, Actor: cloudActor, Machine: m.Name,
				Data: map[string]any{"provider": w.Provider, "size": w.Size, "boot_s": w.BootS, "image": w.Image}}
		case w.State == api.WorkerStarting && now.Sub(w.CreatedAt) > lp.pol.BootTimeout:
			retireLive(lp, w, fmt.Sprintf("did not join within %s", lp.pol.BootTimeout))
			s.backoffProvider(w.Provider, now, "worker "+w.Name+" did not join")
			continue
		case (w.State == api.WorkerJoined || w.State == api.WorkerDraining) && !joined:
			retireLive(lp, w, "its machine was removed")
			continue
		}
		if joined {
			if len(m.Jobs) > 0 {
				if w.FirstLeaseAt == nil {
					w.FirstLeaseAt = new(now)
					w.FirstLeaseS = now.Sub(w.CreatedAt).Seconds()
					s.log.Info("cloud: first job on worker", "worker", w.Name, "boot_s", int(w.BootS), "first_lease_s", int(w.FirstLeaseS))
				}
				w.IdleSince = nil
			} else if w.IdleSince == nil {
				w.IdleSince = new(now)
			}
		}
		if ev != nil || !reflect.DeepEqual(was, w) {
			if err := s.store.PutCloudWorker(ctx, org, w, ev); err != nil {
				return err
			}
		}
		live = append(live, w)
	}
	// Orphans: a VM with this server's prefix and no live record. A bake VM belongs to a running
	// bake; one left by a server that was killed mid-bake is an orphan too.
	for _, lp := range provs {
		s.cloud.mu.Lock()
		b := s.cloud.bakes[lp.cfg.Name]
		baking := b != nil && b.running
		s.cloud.mu.Unlock()
		for name, vm := range lp.vms {
			if known[name] || baking && strings.HasPrefix(name, s.cloud.prefix+cloud.BakeTag) || vm.State == cloud.StateGone {
				continue
			}
			if m, ok := byWorker[name]; ok {
				// Its machine joined: drained first, and left until what it runs has ended.
				if busy, err := s.drainedBusy(ctx, org, m); err != nil || busy {
					if err != nil {
						notes = append(notes, err.Error())
					} else {
						notes = append(notes, fmt.Sprintf("VM %s has no worker record but runs jobs: left until they end", name))
					}
					stuck = true
					continue
				}
			}
			if err := lp.conn.Destroy(ctx, vm.ID); err != nil {
				notes, stuck = append(notes, fmt.Sprintf("deleting orphan %s: %v", name, err)), true
				continue
			}
			s.dropMachine(ctx, org, name, byWorker)
			delete(lp.vms, name)
			s.act(fmt.Sprintf("deleted VM %s on %s: no worker record owns it", name, lp.cfg.Name))
		}
	}
	// What each provider still has: live workers' VMs and orphans not deleted (keepsInUse).
	liveNames := map[string]bool{}
	for _, w := range live {
		liveNames[w.Name] = true
	}
	s.cloud.mu.Lock()
	for _, lp := range provs {
		n := 0
		for name, vm := range lp.vms {
			if vm.State != cloud.StateGone && (liveNames[name] || !known[name]) {
				n++
			}
		}
		s.cloud.vms[lp.cfg.Name] = n
	}
	s.cloud.mu.Unlock()
	if now.Sub(s.cloud.lastPrune) >= time.Hour { // the history of removed workers, on or off
		s.cloud.lastPrune = now
		if err := s.store.PruneCloudWorkers(ctx, org, now.Add(-cloudKeep)); err != nil {
			return err
		}
	}
	if off {
		return s.cloudOff(ctx, org, provs, live, byWorker, notes, now)
	}

	// Images: bake one for this release where there is none.
	release := s.opts.Version
	for _, lp := range provs {
		if _, ok := lp.conn.(cloud.Baker); ok {
			if note := s.ensureImage(ctx, org, lp, release, now); note != "" {
				notes = append(notes, note)
			}
		}
	}

	// Plan.
	in := cloud.Input{Now: now, Policy: pol}
	s.cloud.mu.Lock()
	in.LastScale = s.cloud.lastScale
	for _, lp := range provs {
		if bo, ok := s.cloud.backoff[lp.cfg.Name]; !ok || !now.Before(bo.until) {
			in.Providers = append(in.Providers, lp.pol)
		}
	}
	s.cloud.mu.Unlock()
	// Class limits hold on workers too: the planner counts each worker's running jobs per class.
	settings, err := s.store.Settings(ctx, org)
	if err != nil {
		return err
	}
	in.Limits = settings.Limits
	classOf := map[string]string{}
	if len(live) > 0 {
		running, err := s.store.Jobs(ctx, org, api.JobFilter{States: []string{api.StateRunning}, Limit: allJobs})
		if err != nil {
			return err
		}
		for _, j := range running {
			classOf[j.ID] = j.Spec.Cost.Class
		}
	}
	for _, w := range live {
		lw := cloud.LiveWorker{Name: w.Name, Provider: w.Provider, State: w.State, CPUs: w.CPUs, Mem: w.Memory,
			Created: w.CreatedAt, Ending: w.EndsAt != nil}
		if lp := provs[w.Provider]; lp != nil {
			lw.Labels = lp.pol.Labels
		}
		if m, ok := byWorker[w.Name]; ok {
			lw.Jobs, lw.Free = len(m.Jobs), cloud.Res{CPUs: m.FreeCPUs, Mem: m.FreeMem}
			lw.Labels = m.Labels
			if silent := now.Sub(m.LastSeen); silent >= store.OnlineWindow {
				lw.Offline, lw.Free = silent, cloud.Res{}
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
	if !canJoin {
		in.Providers = nil
	}
	if len(in.Providers) > 0 || len(in.Workers) > 0 { // else the queue changes nothing
		if in.Queue, err = s.cloudQueue(ctx, org); err != nil {
			return err
		}
	}
	plan := cloud.Decide(in)

	byName := map[string]api.CloudWorker{}
	for _, w := range live {
		byName[w.Name] = w
	}
	for _, d := range plan.Drain {
		w := byName[d.Name]
		if _, err := s.store.SetMachineState(ctx, org, byWorker[w.Name].Name, sched.Draining, cloudActor); err != nil {
			notes = append(notes, fmt.Sprintf("draining %s: %v", w.Name, err))
			continue
		}
		w.State, w.Reason = api.WorkerDraining, d.Reason
		if err := s.store.PutCloudWorker(ctx, org, w, nil); err != nil {
			return err
		}
	}
	for _, d := range plan.Delete {
		w := byName[d.Name]
		if lp := provs[w.Provider]; lp != nil {
			if _, gone, err := s.retire(ctx, org, lp.conn, w, cmp.Or(w.Reason, d.Reason), false); err != nil || !gone {
				if err != nil {
					notes = append(notes, err.Error())
				}
				stuck = true
			}
		}
	}
	if stuck && len(plan.Start) > 0 {
		// A worker that should be gone still runs: starting another could pass max_workers or
		// max_cpus. The next pass tries the delete again.
		notes = append(notes, fmt.Sprintf("not starting %d worker(s) while a worker or VM that should go is still there", len(plan.Start)))
		plan.Start = nil
		plan.Why += " (held: a delete is pending)"
	}
	for _, st := range plan.Start {
		if err := s.startWorker(ctx, org, provs[st.Provider], st, in.Queue, release); err != nil {
			notes = append(notes, fmt.Sprintf("starting a worker on %s: %v", st.Provider, err))
			s.backoffProvider(st.Provider, now, err.Error())
		}
	}
	if len(plan.Start) > 0 {
		s.cloud.mu.Lock()
		s.cloud.lastScale = now
		s.cloud.mu.Unlock()
	}
	s.decided(plan.Why, notes)
	return nil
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
		n := cloud.Need{ID: j.ID, Requires: j.Spec.Requires, Class: j.Spec.Cost.Class, Overflow: j.Overflow, OwnWait: time.Duration(j.OwnWaitS * float64(time.Second))}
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
		out = append(out, api.CloudSize{Name: s.Name, CPUs: s.CPUs, Memory: api.FormatMem(s.Mem), CostPerHour: s.CostPerHour})
	}
	return out
}

// removeAt is when the loop removes w if nothing changes: a starting worker that has not
// joined by its boot_timeout, an idle one at its idle_timeout (not before min_lifetime). Nil
// for one that works, drains or is gone.
func removeAt(w api.CloudWorker, pp cloud.ProviderPolicy, pol cloud.Policy) *time.Time {
	var t time.Time
	switch {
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
		if w.BootS > 0 {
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

// startWorker records a worker, makes its join code and asks the provider for it.
func (s *Server) startWorker(ctx context.Context, org string, lp *liveProvider, st cloud.Start, queue []cloud.Need, release string) error {
	var r [workerNameRand]byte
	rand.Read(r[:])
	const digits = "abcdefghijklmnopqrstuvwxyz0123456789"
	name := []byte(s.cloud.prefix + "w")
	for _, b := range r {
		name = append(name, digits[int(b)%len(digits)])
	}
	now := s.now()
	w := api.CloudWorker{Name: string(name), Provider: lp.cfg.Name, Size: st.Size.Name, State: api.WorkerCreating,
		CPUs: st.Size.CPUs, Memory: st.Size.Mem, CostPerHour: st.Size.CostPerHour, CreatedAt: now,
		Reason: fmt.Sprintf("for %d queued jobs", len(st.Jobs)), Jobs: st.Jobs}
	for _, n := range queue {
		if slices.Contains(st.Jobs, n.ID) {
			w.WaitS = max(w.WaitS, n.OwnWait.Seconds())
		}
	}
	w.Image = s.cloud.imageFor(lp.cfg.Name, lp.conn)
	// The record first: a VM the provider made is never one the server does not know.
	if err := s.store.PutCloudWorker(ctx, org, w, nil); err != nil {
		return err
	}
	code := newSecret("plj_")
	if err := s.store.CreateWorkerInvite(ctx, org, hashSecret(code), now.Add(lp.pol.BootTimeout+inviteSlack), w.Name); err != nil {
		return err
	}
	j := cloud.Join{Server: strings.TrimRight(s.opts.PublicURL, "/"), Pin: s.opts.ServerPin, Code: code, Name: w.Name,
		CPUs: st.Size.CPUs, Mem: st.Size.Mem, Labels: lp.pol.Labels}
	script := cloud.InstallScript(j)
	if w.Image != "" {
		script = cloud.JoinScript(j)
	}
	vm, err := lp.conn.Provision(ctx, cloud.WorkerSpec{Name: w.Name, Size: w.Size, Image: w.Image, Script: script})
	switch {
	case errors.Is(err, cloud.ErrRefused):
		s.goneWorker(ctx, org, w, "the provider refused it: "+err.Error())
		return err
	case err != nil:
		// No clear answer (a timeout): the VM may exist. The record stays, creating: the
		// provider's list shows the VM (it goes on) or not (gone after creatingGrace).
		w.Reason = cloud.Scrub("the provider's answer was unclear: " + err.Error())
		if perr := s.store.PutCloudWorker(ctx, org, w, nil); perr != nil {
			return perr
		}
		return err
	}
	w.ID, w.State = vm.ID, api.WorkerStarting
	img := cmp.Or(w.Image, "stock image (installs at boot)")
	return s.store.PutCloudWorker(ctx, org, w, &api.Event{Type: api.EvCloudWorkerStarted, Actor: cloudActor,
		Data: map[string]any{"worker": w.Name, "provider": w.Provider, "size": w.Size, "image": img, "jobs": st.Jobs}})
}

// retire removes a worker without cutting off a job. Its machine is drained first, so it takes
// no new job, and then looked up afresh: while it still runs a job the worker stays, draining,
// and the loop deletes it once the job ends. Otherwise its VM is deleted, then its machine, and
// the worker is recorded gone. force (an operator's remove) deletes even with jobs running:
// those are requeued. gone is false while the worker stays; a failed delete is an error and
// leaves the worker counted against the caps, to be tried again.
func (s *Server) retire(ctx context.Context, org string, conn cloud.Provider, w api.CloudWorker, why string, force bool) (api.CloudWorker, bool, error) {
	if !force {
		if w.State == api.WorkerCreating || w.State == api.WorkerStarting {
			// Not waiting to join any more: from now its code gets no machine (Join).
			w.State, w.Reason = api.WorkerDraining, why
			if err := s.store.PutCloudWorker(ctx, org, w, nil); err != nil {
				return w, false, err
			}
		}
		byWorker, err := s.machinesByWorker(ctx, org)
		if err != nil {
			return w, false, err
		}
		if m, ok := byWorker[w.Name]; ok {
			busy, err := s.drainedBusy(ctx, org, m)
			if err != nil {
				return w, false, err
			}
			if busy {
				if w.State != api.WorkerDraining || w.Reason != why {
					w.State, w.Reason = api.WorkerDraining, why
					if err := s.store.PutCloudWorker(ctx, org, w, nil); err != nil {
						return w, false, err
					}
				}
				return w, false, nil
			}
		}
	}
	if w.ID != "" {
		if err := conn.Destroy(ctx, w.ID); err != nil {
			return w, false, fmt.Errorf("deleting %s: %w", w.Name, err)
		}
		s.act(fmt.Sprintf("deleted worker %s on %s: %s", w.Name, w.Provider, why))
	}
	byWorker, err := s.machinesByWorker(ctx, org)
	if err != nil {
		return w, false, err
	}
	s.dropMachine(ctx, org, w.Name, byWorker)
	return w, true, s.goneWorker(ctx, org, w, why)
}

// drainedBusy drains machine m (it takes no new job from then on) and reports whether it still
// runs a job, read afresh after the drain.
func (s *Server) drainedBusy(ctx context.Context, org string, m api.Machine) (bool, error) {
	if m.State != sched.Draining {
		if _, err := s.store.SetMachineState(ctx, org, m.Name, sched.Draining, cloudActor); err != nil {
			return false, fmt.Errorf("draining %s: %w", m.Name, err)
		}
	}
	ms, err := s.store.Machines(ctx, org)
	if err != nil {
		return false, err
	}
	for _, x := range ms {
		if x.Name == m.Name {
			return len(x.Jobs) > 0, nil
		}
	}
	return false, nil
}

const offWhy = "off (cloud.config_put enabled: true turns it on)"

// cloudOff winds down while cloud overflow is off: a worker without jobs is deleted, one with
// jobs drained and deleted once they end; with nothing left, each provider's own resources go
// (Tidier), and the loop looks again only every few minutes.
func (s *Server) cloudOff(ctx context.Context, org string, provs map[string]*liveProvider, live []api.CloudWorker, byWorker map[string]api.Machine, notes []string, now time.Time) error {
	left := 0
	for _, w := range live {
		lp := provs[w.Provider]
		if lp == nil {
			left++
			continue
		}
		// Drained, deleted once what it runs has ended.
		if _, gone, err := s.retire(ctx, org, lp.conn, w, "cloud overflow is off", false); err != nil || !gone {
			if err != nil {
				notes = append(notes, err.Error())
			}
			left++
		}
	}
	if left > 0 {
		s.decided(fmt.Sprintf("off: %d workers finish their jobs, then are deleted", left), notes)
		return nil
	}
	clean := len(provs) > 0
	for _, lp := range provs {
		if len(lp.vms) > 0 {
			clean = false // deleted this pass: tidy once the provider shows them gone
			continue
		}
		t, ok := lp.conn.(cloud.Tidier)
		s.cloud.mu.Lock()
		done := s.cloud.tidied[lp.cfg.Name]
		s.cloud.mu.Unlock()
		if !ok || done {
			continue
		}
		gone, err := t.Tidy(ctx)
		for _, g := range gone {
			s.act(fmt.Sprintf("deleted %s on %s: cloud overflow is off and no worker is left", g, lp.cfg.Name))
		}
		if err != nil {
			notes, clean = append(notes, fmt.Sprintf("provider %s: %v", lp.cfg.Name, err)), false
			continue
		}
		s.cloud.mu.Lock()
		s.cloud.tidied[lp.cfg.Name] = true
		s.cloud.mu.Unlock()
	}
	if clean && len(notes) == 0 {
		s.cloud.mu.Lock()
		s.cloud.quietTill = now.Add(offQuiet)
		s.cloud.mu.Unlock()
	}
	s.decided(offWhy, notes)
	return nil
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

func (s *Server) dropMachine(ctx context.Context, org, worker string, byWorker map[string]api.Machine) {
	if m, ok := byWorker[worker]; ok {
		if err := s.store.RemoveMachine(ctx, org, m.Name, cloudActor); err != nil && !api.IsCode(err, api.CodeNotFound) {
			s.log.Error("cloud: removing a worker's machine", "machine", m.Name, "err", err)
		}
	}
}

func (s *Server) goneWorker(ctx context.Context, org string, w api.CloudWorker, why string) error {
	now := s.now()
	w.State, w.Reason, w.GoneAt = api.WorkerGone, cloud.Scrub(why), new(now)
	why = w.Reason
	hours := now.Sub(w.CreatedAt).Hours()
	return s.store.PutCloudWorker(ctx, org, w, &api.Event{Type: api.EvCloudWorkerRemoved, Actor: cloudActor,
		Data: map[string]any{"worker": w.Name, "provider": w.Provider, "size": w.Size, "reason": why,
			"hours": hours, "cost": hours * w.CostPerHour, "boot_s": w.BootS}})
}

// readyImage is a provider's image for a release; the image string is the provider's own. It
// holds for the connector it was found or baked with only: a config change (another account,
// image name or location) makes a new connector, and the image is looked up again.
type readyImage struct {
	release, image string
	conn           cloud.Provider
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

// ensureImage keeps the provider's ready image for release known, and starts a bake where there
// is none. It says why not, when it cannot.
func (s *Server) ensureImage(ctx context.Context, org string, lp *liveProvider, release string, now time.Time) string {
	s.cloud.mu.Lock()
	ready := s.cloud.images[lp.cfg.Name]
	var b bake
	if p := s.cloud.bakes[lp.cfg.Name]; p != nil {
		b = *p
	}
	s.cloud.mu.Unlock()
	if ready.release == release && ready.image != "" && ready.conn == lp.conn {
		return ""
	}
	// A running bake sets the image when done; after a failure the next try waits bakeRetry.
	if b.release == release && b.running {
		return ""
	}
	if b.release == release && b.err != "" && now.Sub(b.failed) < bakeRetry {
		return fmt.Sprintf("provider %s: workers install at boot (slower): the last bake failed (%s)", lp.cfg.Name, b.err)
	}
	img, err := lp.conn.(cloud.Baker).Image(ctx, release)
	if err != nil {
		return fmt.Sprintf("provider %s: image: %v", lp.cfg.Name, err)
	}
	s.cloud.mu.Lock()
	s.cloud.images[lp.cfg.Name] = readyImage{release, img, lp.conn}
	s.cloud.mu.Unlock()
	if img != "" {
		return ""
	}
	if err := s.startBake(org, lp.cfg.Name, lp.conn, false); err != nil {
		return fmt.Sprintf("provider %s: workers install at boot (slower): %v", lp.cfg.Name, err)
	}
	return ""
}

// startBake bakes the provider's image for the server's release in the background. Without
// force it does not start again within bakeRetry of a failure.
func (s *Server) startBake(org, provider string, conn cloud.Provider, force bool) error {
	baker, ok := conn.(cloud.Baker)
	if !ok {
		return fmt.Errorf("provider %s cannot bake images", provider)
	}
	release := s.opts.Version
	if !api.IsReleaseVersion(release) {
		return fmt.Errorf("server version %q is no release: only a release's downloads can be baked", release)
	}
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		if s.releaseFile(release, f) == "" {
			return fmt.Errorf("the downloads dir lacks %s of %s (pitlane release fetch)", f, release)
		}
	}
	if !strings.HasPrefix(s.opts.PublicURL, "https://") {
		return errors.New("baking downloads from the server's https public_url, which is not set")
	}
	cs := s.cloud
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.stopping {
		return errors.New("the server is stopping")
	}
	b := cs.bakes[provider]
	switch {
	case b != nil && b.running:
		return nil
	case b != nil && !force && b.release == release && b.err != "" && s.now().Sub(b.failed) < bakeRetry:
		return fmt.Errorf("the last bake failed (%s); next try after %s", b.err, b.failed.Add(bakeRetry).UTC().Format(time.TimeOnly))
	}
	b = &bake{release: release, since: s.now(), running: true}
	cs.bakes[provider] = b
	cs.tidied[provider] = false // a bake makes the network anew: tidy again once off
	script := cloud.BakeScript(strings.TrimRight(s.opts.PublicURL, "/"), s.opts.ServerPin, release)
	cs.bg.Add(1)
	go func() {
		defer cs.bg.Done()
		ctx, cancel := context.WithTimeout(cs.life, bakeTimeout)
		defer cancel()
		s.log.Info("cloud: baking the worker image", "provider", provider, "release", release)
		img, err := baker.Bake(ctx, release, script)
		cs.mu.Lock()
		b.running = false
		data := map[string]any{"provider": provider, "release": release, "s": s.now().Sub(b.since).Seconds()}
		if err != nil {
			b.err, b.failed = cloud.Scrub(err.Error()), s.now()
			data["error"] = b.err
		} else {
			if cs.conns[provider].p == conn { // else the config changed meanwhile: looked up anew
				cs.images[provider] = readyImage{release, img, conn}
			}
			data["image"] = img
		}
		cs.mu.Unlock()
		if err != nil {
			s.log.Error("cloud: bake failed", "provider", provider, "err", b.err)
		} else {
			s.log.Info("cloud: worker image ready", "provider", provider, "image", img)
		}
		if err := s.store.CloudEvent(context.Background(), api.Event{Org: org, Type: api.EvCloudBaked, Actor: cloudActor, Data: data}); err != nil {
			s.log.Error("cloud: recording the bake", "err", err)
		}
	}()
	return nil
}
