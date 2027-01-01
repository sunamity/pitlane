// Package server is `pitlane serve`: the HTTP API over a Store and the git relay, the lease long-poll,
// the event stream and the lease reaper. Routes and scope checks come from api.Ops.
package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cachestore"
	"github.com/sunamity/pitlane/internal/gitrelay"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/snapstore"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/sqlite"
	"github.com/sunamity/pitlane/internal/vcs"
)

// Options configure New.
type Options struct {
	DataDir   string           // database, logs, git mirrors, admin.token
	PublicURL string           // shown in invites; default: http://<ListenAddr> on a tailnet, else the URL the invite request came in on
	Logger    *slog.Logger     // default slog.Default()
	Now       func() time.Time // clock of the server and its store; tests inject a fake one
	// DownloadsDir holds the release binaries the installer downloads (GET /dl/{file});
	// default <DataDir>/downloads.
	DownloadsDir string
	Version      string // this binary's version, for doctor and pinned install commands
	// ReleaseRepo is the GitHub repository (owner/name) whose releases carry install.sh; it goes
	// into the gh install command of invites. Empty: invites offer no gh command.
	ReleaseRepo string
	// ListenAddr is the resolved listen address (IP:port). A tailnet address is the default
	// public URL; Main leaves it empty for --listen-unsafe.
	ListenAddr string
	// Login, when set, logs people in through an authenticating proxy (serve.yaml auth).
	Login *proxyauth.Login
	// GitHubTokenFile holds the token the VCS sync reads GitHub with (serve.yaml
	// github_token_file); GitHubAPIURL replaces the GitHub API (github_api_url: GitHub
	// Enterprise Server, tests). Without a token file the Work view shows Pitlane's own jobs.
	GitHubTokenFile string
	GitHubAPIURL    string
	// GitHubWriteTokenFile holds a token that may comment on pull requests (serve.yaml
	// github_write_token_file): a decision on an approval is then posted to its pull request.
	// Empty (the default): Pitlane never writes to the repository host.
	GitHubWriteTokenFile string
	// JoinURL is the server's public address (serve.yaml join_url), e.g. a tunnel to
	// ui_listen: invites then carry a join link there, for computers not on the tailnet yet.
	JoinURL string
	// Tailscale, when set, lets the server give each joining machine a one-time Tailscale auth
	// key (join.tailnet_key).
	Tailscale *TailscaleConfig
	// ServerPin is the pin of the public TLS listener's self-signed key (serve.yaml tls
	// self_signed): invites and join links for an https public URL carry it.
	ServerPin string
	// PublicTLS says the server has the public TLS listener (serve.yaml tls): invites for an
	// https public URL then need no tailnet.
	PublicTLS bool
	// AdminFrom are the addresses whose admin operations the public listener serves
	// (tls.admin_from); PublicJoinRequests serves join requests there (tls.join_requests).
	AdminFrom          []netip.Prefix
	PublicJoinRequests bool
}

// Server serves the API. Create with New, serve Handler(), run Run for the reaper, Close at the end.
type Server struct {
	opts   Options
	store  store.Store
	relay  *gitrelay.Relay
	caches *cachestore.Store // synced cache entries (caches.go)
	// snapshots holds the projects' snapshot caches, snaps the producer claims and vcs answers
	// (snapshots.go); onBranch asks a project's vcs whether a commit is on a branch.
	snapshots *snapstore.Store
	snaps     snapshotState
	onBranch  func(ctx context.Context, p api.Project, branch, commit string) (bool, error)
	// branchCommits lists the newest commits on a project's branch, newest first (one request).
	branchCommits func(ctx context.Context, p api.Project, branch string) ([]string, error)
	log           *slog.Logger
	vcs           *vcs.Syncer // the Work view's sync of pull requests and releases

	handlerMap map[string]handler

	mu      sync.Mutex
	waiting map[string]int     // "org/machine" -> open lease polls
	rollout rollout            // machines upgrading to the server's release (upgrade.go)
	baseIDs map[string]baseIDs // base image tar path -> its image IDs (baseImageIDs)
	// mismatched holds the job leases answered base_mismatch (lease ID -> the machine's version
	// and when), for machineReport.
	mismatched map[string]mismatch

	// gitSlots bounds concurrent git uploads and bundle builds, server-wide (disk, CPU).
	gitSlots   chan struct{}
	uploadWait time.Duration // uploadSlotWait; tests shorten it

	cloud *cloudState // cloud overflow workers (cloud.go)

	screens *screensHub // screens runs waiting for or taken by screens machines (screens.go)

	// cop refuses cross-origin state-changing requests authenticated by the session cookie.
	cop *http.CrossOriginProtection
	// csrfKey keys the CSRF tokens of people the proxy logs in (proxyCSRF).
	csrfKey []byte

	// Join requests: a token bucket per source address, the open polls of each request, and a
	// slot per open poll, server-wide (tests shrink it).
	joinBuckets *buckets
	joinPolls   *livePolls
	pollSlots   chan struct{}

	// attachBuckets rate-limits attachment uploads per token.
	attachBuckets *buckets
	// renderSlots bounds the marked screenshots drawn at once, server-wide (renderConcurrency).
	renderSlots chan struct{}
	// renders counts the marked screenshots drawn, for tests.
	renders atomic.Int64
	// httpClient posts decisions to the repository host; bg tracks those posts.
	httpClient *http.Client

	tailscale         *tailscaleAPI // nil without serve.yaml tailscale
	tailnetKeyBuckets *buckets
	// publicAnon and publicAuth rate-limit the public listener per source address: requests
	// without a token, and refused tokens.
	publicAnon *buckets
	publicAuth *buckets
	bg         sync.WaitGroup
}

// Git work limits: at most gitConcurrency uploads and bundle builds at once. An upload that finds
// no slot within uploadSlotWait is refused with `busy` (the CLI retries); a machine's bundle
// download waits for a slot, since the machine can do nothing else with its lease meanwhile.
const (
	gitConcurrency = 4
	uploadSlotWait = 5 * time.Second
)

// gitSlot takes a slot, waiting at most wait (forever if wait < 0) or until ctx ends. It returns
// the release function, or a `busy` error.
func (s *Server) gitSlot(ctx context.Context, wait time.Duration) (func(), error) {
	release := func() { <-s.gitSlots }
	select {
	case s.gitSlots <- struct{}{}:
		return release, nil
	default:
	}
	var timeout <-chan time.Time
	if wait >= 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case s.gitSlots <- struct{}{}:
		return release, nil
	case <-timeout:
		return nil, api.E(api.CodeBusy, "retry", "the server is busy with %d git uploads and bundles; retry in a few seconds", gitConcurrency)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// New opens the data directory (creating it and the SQLite database if needed).
func New(ctx context.Context, opts Options) (*Server, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DataDir == "" {
		return nil, errors.New("server: DataDir is required")
	}
	if err := os.MkdirAll(opts.DataDir, 0o750); err != nil {
		return nil, err
	}
	if opts.DownloadsDir == "" {
		opts.DownloadsDir = DefaultDownloadsDir(opts.DataDir)
	}
	s := &Server{opts: opts, log: opts.Logger, waiting: map[string]int{}, baseIDs: map[string]baseIDs{}, mismatched: map[string]mismatch{}, gitSlots: make(chan struct{}, gitConcurrency),
		uploadWait: uploadSlotWait, cop: http.NewCrossOriginProtection(), joinBuckets: newBuckets(joinBurst, joinRefill, maxBuckets),
		joinPolls: newLivePolls(maxPollsPerRequest), pollSlots: make(chan struct{}, maxJoinPolls),
		attachBuckets: newBuckets(attachBurst, attachRefill, maxBuckets), screens: newScreensHub(), renderSlots: make(chan struct{}, renderConcurrency), httpClient: &http.Client{},
		tailnetKeyBuckets: newBuckets(tailnetKeyBurst, tailnetKeyRefill, 1),
		publicAnon:        newBuckets(publicAnonBurst, publicAnonRefill, maxBuckets), publicAuth: newBuckets(publicAuthBurst, publicAuthRefill, maxBuckets)}
	if opts.Tailscale != nil {
		s.tailscale = newTailscaleAPI(*opts.Tailscale)
	}
	key, err := loadOrCreateKey(filepath.Join(opts.DataDir, "csrf.key"))
	if err != nil {
		return nil, fmt.Errorf("the CSRF key: %w", err)
	}
	s.csrfKey = key
	if s.cloud, err = newCloudState(opts.DataDir); err != nil {
		return nil, err
	}
	s.cloud.started = s.now()
	st, err := sqlite.Open(ctx, sqlite.Options{
		Path:    filepath.Join(opts.DataDir, "pitlane.db"),
		LogDir:  filepath.Join(opts.DataDir, "logs"),
		Now:     opts.Now,
		Waiting: s.waitingMachines,
		// Release holds last while the machine's upgrade is coming.
		UpgradeComing: s.upgradeComingFor,
	})
	if err != nil {
		return nil, fmt.Errorf("opening the database: %w", err)
	}
	relay, err := gitrelay.New(filepath.Join(opts.DataDir, "git"), filepath.Join(opts.DataDir, "tmp"))
	if err != nil {
		st.Close()
		return nil, err
	}
	s.store, s.relay = st, relay
	s.caches = cachestore.New(filepath.Join(opts.DataDir, "caches"), nil)
	s.snapshots = snapstore.New(filepath.Join(opts.DataDir, "snapshots"), opts.Now)
	s.vcs = vcs.New(st, vcs.Options{TokenFile: opts.GitHubTokenFile, APIURL: opts.GitHubAPIURL, Now: opts.Now, Logger: opts.Logger})
	s.onBranch = s.vcs.OnBranch
	s.branchCommits = s.vcs.BranchCommits
	s.handlerMap = s.handlers()
	s.sweepUploads(time.Time{}) // no upload runs before the server serves
	return s, nil
}

func (s *Server) now() time.Time { return s.opts.Now() }

// loadOrCreateKey reads a 32-byte secret from path, creating it (mode 0600) when missing.
func loadOrCreateKey(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil && len(b) == 32 {
		return b, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	b := make([]byte, 32)
	rand.Read(b)
	return b, os.WriteFile(path, b, 0o600)
}

// Close waits for background posts to the repository host and closes the store. Stop Run and
// the HTTP server first.
func (s *Server) Close() error {
	s.bg.Wait()
	return s.store.Close()
}

// How often the retention task runs, and how long after start it first runs.
const (
	retentionEvery = time.Hour
	retentionFirst = time.Minute
)

// Run reaps expired leases and asks for preemptions every second, applies the retention every
// hour, and syncs the projects' pull requests and releases, until ctx is done.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	retain := time.NewTimer(retentionFirst)
	defer retain.Stop()
	var pass sync.WaitGroup
	defer pass.Wait() // the store is closed after Run returns
	pass.Add(1)
	go func() {
		defer pass.Done()
		s.vcs.Run(ctx)
	}()
	pass.Add(1)
	go func() {
		defer pass.Done()
		s.runCloud(ctx)
	}()
	pass.Add(1)
	go func() {
		defer pass.Done()
		s.moveOutputs(ctx, time.Minute)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if r, err := s.store.Reap(ctx, api.DefaultOrg); err != nil && ctx.Err() == nil {
				s.log.Error("reaper", "err", err)
			} else {
				if r.Stalled > 0 {
					s.log.Warn("reaper: the server stalled and could not take heartbeats; running leases get a fresh TTL",
						"stalled", r.Stalled.Round(time.Millisecond), "leases", r.Extended)
				}
				if r.Expired > 0 {
					s.log.Info("reaper: expired leases handled", "jobs", r.Expired)
				}
			}
			if n, err := s.store.Preempt(ctx, api.DefaultOrg); err != nil && ctx.Err() == nil {
				s.log.Error("preemption", "err", err)
			} else if n > 0 {
				s.log.Info("preemption: asked machines to stop jobs for higher-priority ones", "jobs", n)
			}
		case <-retain.C:
			// In the background: a long git gc must not hold up lease reaping. The timer is
			// re-armed only when the pass ends, so passes never overlap.
			pass.Add(1)
			go func() {
				defer pass.Done()
				s.retainWork(ctx, time.Now())
				s.retain(ctx, time.Now())
				if n := s.sweepScreens(time.Now().Add(-screensRetention)); n > 0 {
					s.log.Info("retention: removed unused screenshots", "files", n)
				}
				retain.Reset(retentionEvery)
			}()
		}
	}
}

// moveOutputs moves the outputs of jobs from before job_outputs out of their rows, once per
// start (Store.MoveOutputs). It rests after each job as long as that one took, so requests get
// the database in between. A job that cannot be moved is logged and left to the next start; the
// move goes on after errorRest, so a failure of every job (a full disk) does not fill the log.
func (s *Server) moveOutputs(ctx context.Context, errorRest time.Duration) {
	start, moved, next := time.Now(), 0, int64(0)
	for {
		at := time.Now()
		n, one, err := s.store.MoveOutputs(ctx, next)
		rest := max(time.Since(at), 5*time.Millisecond)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.log.Error("moving job outputs out of the job rows: going on without this job until the next start", "err", err)
			rest = errorRest
		case n == 0:
			if moved > 0 {
				s.log.Info("moved job outputs out of the job rows", "jobs", moved, "took", time.Since(start).Round(time.Second))
			}
			return
		case one:
			if moved++; moved == 1 {
				s.log.Info("moving job outputs out of the job rows, in the background")
			}
		}
		next = n
		select {
		case <-ctx.Done():
			return
		case <-time.After(rest):
		}
	}
}

// retain deletes jobs that finished longer than the retention ago (rows, logs, outputs), then
// prunes each project's mirror of commits no stored job uses and nobody has uploaded, negotiated
// or submitted within the retention. It logs one summary line, nothing per job.
func (s *Server) retain(ctx context.Context, now time.Time) {
	s.joinBuckets.purge(now)
	s.attachBuckets.purge(now)
	org := api.DefaultOrg
	st, err := s.store.Settings(ctx, org)
	if err != nil {
		s.log.Error("retention", "err", err)
		return
	}
	s.retainImages(ctx, org, st, now)
	s.enforceCacheQuota(org, st, nil)
	s.retainAllSnapshots(ctx, org)
	s.retainApprovals(ctx, org, st, now)
	s.retainOutputs(ctx, org, st, now)
	keepFor := store.Retention(st)
	if keepFor == 0 {
		return
	}
	cutoff := now.Add(-keepFor)
	jobs, err := s.store.Purge(ctx, org, cutoff)
	if err != nil {
		s.log.Error("retention: purging jobs", "err", err)
	}
	commits, err := s.store.Commits(ctx, org)
	if err != nil {
		s.log.Error("retention: listing commits", "err", err)
		return
	}
	projects, err := s.relay.Projects(org)
	if err != nil {
		s.log.Error("retention: listing mirrors", "err", err)
		return
	}
	pruned := 0
	for _, p := range projects {
		n, err := s.relay.Prune(ctx, org, p, commits[p], cutoff)
		if err != nil {
			s.log.Error("retention: pruning mirror", "project", p, "err", err)
		}
		pruned += n
	}
	if jobs > 0 || pruned > 0 {
		s.log.Info("retention: removed old data", "jobs", jobs, "mirror_commits", pruned, "older_than", cutoff.UTC().Format(time.RFC3339))
	}
}

// retainOutputs applies outputs_retention.
func (s *Server) retainOutputs(ctx context.Context, org string, st api.Settings, now time.Time) {
	keep, cached := store.OutputsRetention(st)
	if keep == 0 {
		return
	}
	n, err := s.store.PurgeOutputs(ctx, org, now.Add(-keep), now.Add(-cached))
	if err != nil {
		s.log.Error("retention: job outputs", "err", err)
	}
	if n > 0 {
		s.log.Info("retention: removed old job outputs", "jobs", n, "older_than", now.Add(-keep).UTC().Format(time.RFC3339))
	}
}

// workStale is how long synced pull requests and release state outlive their last sync (a
// project whose vcs was removed, or that moved to another repo).
const workStale = 7 * 24 * time.Hour

// retainWork deletes pull requests closed or merged before the Work view's window, and what no
// sync has written for workStale. It runs with the job retention, whatever its setting.
func (s *Server) retainWork(ctx context.Context, now time.Time) {
	if n, err := s.store.PurgeWork(ctx, api.DefaultOrg, now.Add(-store.WorkWindow), now.Add(-workStale)); err != nil {
		s.log.Error("retention: pull requests", "err", err)
	} else if n > 0 {
		s.log.Info("retention: removed old pull requests", "pull_requests", n)
	}
}

// AdminTokenPath is where the bootstrap admin token is written.
func (s *Server) AdminTokenPath() string { return adminTokenFile(s.opts.DataDir) }

// EnsureAdminToken creates an admin token if none exists and writes its secret to
// AdminTokenPath (0600). It reports whether it created one.
func (s *Server) EnsureAdminToken(ctx context.Context) (bool, error) {
	ok, err := s.store.HasScope(ctx, api.DefaultOrg, api.ScopeAdmin)
	if err != nil || ok {
		return false, err
	}
	name := "admin"
	secret, err := s.CreateToken(ctx, name, api.ScopeAdmin)
	if api.IsCode(err, api.CodeConflict) {
		name = "admin-" + api.NewSecret("")[:10]
		secret, err = s.CreateToken(ctx, name, api.ScopeAdmin)
	}
	if err != nil {
		return false, err
	}
	path := s.AdminTokenPath()
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		return false, err
	}
	return true, os.Chmod(path, 0o600)
}

// CreateToken creates an API token in the default org and returns its secret.
func (s *Server) CreateToken(ctx context.Context, name string, scopes ...string) (string, error) {
	secret := newSecret("plt_")
	_, err := s.store.CreateToken(ctx, api.DefaultOrg, name, scopes, hashSecret(secret), "")
	return secret, err
}

func (s *Server) startWaiting(org, machine string) func() {
	key := org + "/" + machine
	s.mu.Lock()
	s.waiting[key]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.waiting[key]--; s.waiting[key] <= 0 {
			delete(s.waiting, key)
		}
		s.mu.Unlock()
	}
}

func (s *Server) isWaiting(org, machine string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiting[org+"/"+machine] > 0
}

func (s *Server) waitingMachines(org string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for key := range s.waiting {
		if len(key) > len(org) && key[:len(org)+1] == org+"/" {
			out = append(out, key[len(org)+1:])
		}
	}
	return out
}

// poll calls check until it reports done, the store changes no more before wait, or ctx ends.
// The change channel is taken before each check so no change is missed.
func (s *Server) poll(ctx context.Context, wait time.Duration, check func() (bool, error)) error {
	return s.pollUntil(ctx, wait, s.store.Changes, func() (bool, time.Time, error) {
		done, err := check()
		return done, time.Time{}, err
	})
}

// pollUntil calls check until it reports done, changes() fires no more before wait, or ctx
// ends. check may also name a time to check again without a change (a threshold of the
// scheduler's rules); zero means only a change.
func (s *Server) pollUntil(ctx context.Context, wait time.Duration, changes func() <-chan struct{}, check func() (bool, time.Time, error)) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		changed := changes()
		done, recheck, err := check()
		if done || err != nil {
			return err
		}
		var again <-chan time.Time
		var recheckTimer *time.Timer
		if !recheck.IsZero() {
			recheckTimer = time.NewTimer(max(time.Until(recheck), 10*time.Millisecond))
			again = recheckTimer.C
		}
		select {
		case <-changed:
		case <-again:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
		if recheckTimer != nil {
			recheckTimer.Stop()
		}
	}
}

// newSecret returns prefix + 160 random bits.
func newSecret(prefix string) string { return api.NewSecret(prefix) }

func hashSecret(secret string) string { return api.HashSecret(secret) }
