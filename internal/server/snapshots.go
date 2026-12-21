package server

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/snapstore"
	"github.com/sunamity/pitlane/internal/store"
)

// Snapshot caches (architecture §4, Snapshots). Who may write is decided here, at submit, from
// what the server can check itself: the scope declares write, the project's vcs says the commit
// is on the trusted ref (or an operate token primes it), and the submission sets no env of its
// own. A branch name, a label or an env var never grants it. Machines then reach only the
// snapshot cache of the project of a job they hold the lease of; a candidate a producer uploads
// waits apart until its job (and the job's group) passed, and only then becomes an entry.

// pendingMaxAge is how long a candidate waits for its job and group to end before it is dropped.
const pendingMaxAge = 24 * time.Hour

// trustCacheTTL is how long a positive answer of the vcs (commit on the trusted ref) is reused.
const trustCacheTTL = time.Hour

// snapshotState is the server's in-memory snapshot state: the producer claims, one per group
// (or job) and platform, and the vcs answers it reuses.
type snapshotState struct {
	mu     sync.Mutex
	claims map[string]string    // org/project/group-or-job/platform -> job
	trust  map[string]time.Time // repo/ref/commit -> when the vcs said it is on the ref
}

func (st *snapshotState) init() {
	if st.claims == nil {
		st.claims, st.trust = map[string]string{}, map[string]time.Time{}
	}
}

// snapshotGrant decides whether a submission may write the snapshot cache. A prime that cannot
// be honoured is an error; otherwise the answer is read-only with the reason.
func (s *Server) snapshotGrant(ctx context.Context, c *call, p api.Project, req api.SubmitRequest) (store.SnapshotGrant, error) {
	sc, ok := p.Spec.Scopes[req.Scope]
	if !ok || p.Spec.Snapshots == nil || sc.Snapshots != api.SnapshotWrite {
		if req.SnapshotPrime {
			return store.SnapshotGrant{}, api.E(api.CodeBadRequest, "declare `snapshots: write` on the scope and a snapshots block on the project",
				"scope %s/%s does not write snapshots", p.Name, req.Scope)
		}
		return store.SnapshotGrant{}, nil
	}
	if req.SnapshotPrime && !api.ScopeAllows(c.p.Scopes, api.ScopeOperate) {
		return store.SnapshotGrant{}, api.E(api.CodeForbidden, "ask a token with operate scope", "snapshot_prime needs operate scope")
	}
	ref := store.TrustedRef(p.Spec)
	readOnly := func(why string) (store.SnapshotGrant, error) {
		if req.SnapshotPrime {
			return store.SnapshotGrant{}, api.E(api.CodeForbidden, "submit a commit of "+ref+" without --env", "cannot prime snapshots: %s", why)
		}
		return store.SnapshotGrant{Why: "read only: " + why}, nil
	}
	if len(req.Env) > 0 {
		return readOnly("the submission sets env of its own")
	}
	if req.Command != "" {
		return readOnly("the submission runs a command of its own")
	}
	if req.Handoff {
		return readOnly("a hand-off may be withdrawn")
	}
	if p.Spec.VCS == nil {
		if req.SnapshotPrime {
			return store.SnapshotGrant{Write: true, Why: "primed by " + c.p.Name}, nil
		}
		return readOnly("the project has no vcs to check the commit against " + ref)
	}
	on, err := s.onTrustedRef(ctx, p, ref, req.Commit)
	switch {
	case err != nil:
		s.log.Warn("snapshots: cannot check the commit against the trusted ref", "project", p.Name, "ref", ref, "commit", req.Commit, "err", err)
		return readOnly("could not check the commit against " + ref)
	case !on:
		return readOnly("the commit is not on " + ref)
	case req.SnapshotPrime:
		return store.SnapshotGrant{Write: true, Why: "primed by " + c.p.Name + ", commit on " + ref}, nil
	}
	return store.SnapshotGrant{Write: true, Why: "commit on " + ref}, nil
}

// onTrustedRef asks the project's vcs whether commit is on ref, reusing a yes for a while. A no
// is asked again next time: the commit may land meanwhile.
func (s *Server) onTrustedRef(ctx context.Context, p api.Project, ref, commit string) (bool, error) {
	key := p.Spec.VCS.Repo + "\x00" + ref + "\x00" + commit
	s.snaps.mu.Lock()
	s.snaps.init()
	at, ok := s.snaps.trust[key]
	s.snaps.mu.Unlock()
	if ok && s.now().Sub(at) < trustCacheTTL {
		return true, nil
	}
	if s.onBranch == nil {
		return false, errors.New("no vcs")
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	on, err := s.onBranch(cctx, p, ref, commit)
	if err != nil || !on {
		return false, err
	}
	s.snaps.mu.Lock()
	now := s.now()
	for k, t := range s.snaps.trust {
		if now.Sub(t) >= trustCacheTTL {
			delete(s.snaps.trust, k)
		}
	}
	s.snaps.trust[key] = now
	s.snaps.mu.Unlock()
	return true, nil
}

// snapshotRequest is a machine's request about the snapshot cache of a job it holds.
type snapshotRequest struct {
	org, platform string
	job           api.Job
}

// snapshotRequest checks the lease, the platform and that the job's spec reads snapshots.
func (s *Server) snapshotRequest(c *call) (snapshotRequest, error) {
	q := c.r.URL.Query()
	r := snapshotRequest{org: c.org(), platform: api.PlatformOf(c.r.PathValue("platform"))}
	if r.platform == "" {
		return r, api.E(api.CodeBadRequest, "", "platform %q: want one of linux-amd64, linux-arm64", c.r.PathValue("platform"))
	}
	j, err := s.store.LeasedJob(c.r.Context(), r.org, c.p.Machine, q.Get("job"), q.Get("lease"))
	if err != nil {
		return r, err
	}
	if j.Spec.Snapshots == nil {
		return r, api.E(api.CodeNotFound, "declare `snapshots:` on the job's scope", "job %s does not use the snapshot cache", j.ID)
	}
	r.job = j
	return r, nil
}

func snapshotKey(c *call) (string, error) {
	key := c.r.PathValue("key")
	if !api.ValidSnapshotKey(key) {
		return "", api.E(api.CodeBadRequest, "", "snapshot key %q: want 64 lowercase hex digits", key)
	}
	return key, nil
}

func snapshotError(err error) error {
	switch {
	case errors.Is(err, snapstore.ErrInvalid):
		return api.E(api.CodeBadRequest, "", "%v", err)
	case errors.Is(err, snapstore.ErrNotFound):
		return api.E(api.CodeNotFound, "machine.snapshot_list", "no such snapshot entry")
	case errors.Is(err, snapstore.ErrDigest):
		return api.E(api.CodeBadRequest, "upload it again", "the body's SHA-256 is not the one given")
	}
	return err
}

func (s *Server) machineSnapshotList(c *call) (any, error) {
	r, err := s.snapshotRequest(c)
	if err != nil {
		return nil, err
	}
	es, err := s.snapshots.List(r.org, r.job.Project, r.platform)
	if err != nil {
		return nil, snapshotError(err)
	}
	if es == nil {
		es = []api.SnapshotEntry{}
	}
	return api.SnapshotListing{Entries: es}, nil
}

func (s *Server) machineSnapshotGet(c *call) (any, error) {
	r, err := s.snapshotRequest(c)
	if err != nil {
		return nil, err
	}
	key, err := snapshotKey(c)
	if err != nil {
		return nil, err
	}
	f, e, err := s.snapshots.Open(r.org, r.job.Project, r.platform, key)
	if err != nil {
		return nil, snapshotError(err)
	}
	defer f.Close()
	h := c.w.Header()
	h.Set("Content-Type", "application/x-tar")
	h.Set("Content-Length", strconv.FormatInt(e.Size, 10))
	h.Set(api.HeaderSHA256, e.SHA256)
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, f) // a short body is seen by the machine, which drops the file
	return written, nil
}

// claimKey is the producer slot of a job: one per group (or job) and platform.
func claimKey(org string, j api.Job, platform string) string {
	return org + "/" + j.Project + "/" + cmp.Or(j.Group, j.ID) + "/" + platform
}

func (s *Server) machineSnapshotClaim(c *call) (any, error) {
	r, err := s.snapshotRequest(c)
	if err != nil {
		return nil, err
	}
	if !r.job.Spec.Snapshots.Write {
		return api.SnapshotClaim{Why: cmp.Or(r.job.Spec.Snapshots.Why, "read only")}, nil
	}
	key := claimKey(r.org, r.job, r.platform)
	s.snaps.mu.Lock()
	defer s.snaps.mu.Unlock()
	s.snaps.init()
	if holder, ok := s.snaps.claims[key]; ok && holder != r.job.ID {
		return api.SnapshotClaim{Why: "read only: job " + holder + " produces this group's snapshots on " + r.platform}, nil
	}
	s.snaps.claims[key] = r.job.ID
	return api.SnapshotClaim{Write: true, Why: r.job.Spec.Snapshots.Why}, nil
}

// holdsClaim reports whether the job is its group's producer on the platform.
func (s *Server) holdsClaim(org string, j api.Job, platform string) bool {
	s.snaps.mu.Lock()
	defer s.snaps.mu.Unlock()
	return s.snaps.claims[claimKey(org, j, platform)] == j.ID
}

// releaseClaims forgets the claims of a job and its group.
func (s *Server) releaseClaims(org string, j api.Job) {
	prefix := org + "/" + j.Project + "/" + cmp.Or(j.Group, j.ID) + "/"
	s.snaps.mu.Lock()
	defer s.snaps.mu.Unlock()
	for k := range s.snaps.claims {
		if strings.HasPrefix(k, prefix) {
			delete(s.snaps.claims, k)
		}
	}
}

func (s *Server) machineSnapshotPut(c *call) (any, error) {
	r, err := s.snapshotRequest(c)
	if err != nil {
		return nil, err
	}
	key, err := snapshotKey(c)
	if err != nil {
		return nil, err
	}
	if !r.job.Spec.Snapshots.Write || !s.holdsClaim(r.org, r.job, r.platform) {
		return nil, api.E(api.CodeForbidden, "machine.snapshot_claim", "job %s is not the snapshot producer on %s", r.job.ID, r.platform)
	}
	if s.snapshots.Has(r.org, r.job.Project, r.platform, key) {
		io.Copy(io.Discard, io.LimitReader(c.r.Body, 1<<20))
		return api.SnapshotPutResult{}, nil
	}
	limit := r.job.Spec.Snapshots.EntryMax
	if p, err := s.store.Project(c.r.Context(), r.org, r.job.Project); err == nil {
		if m, _, _, ok := store.SnapshotLimits(p.Spec); ok {
			limit = min(limit, m)
		}
	}
	tooLarge := api.E(api.CodeTooLarge, "keep the entry small, or raise the project's snapshots.entry_max",
		"snapshot entry is larger than entry_max (%s)", api.FormatSize(limit))
	if c.r.ContentLength > limit {
		return nil, tooLarge
	}
	sha := strings.ToLower(c.r.URL.Query().Get("sha256"))
	if len(sha) != 64 {
		return nil, api.E(api.CodeBadRequest, "", "pass sha256: the body's SHA-256 in hex")
	}
	cand := snapstore.Candidate{Org: r.org, Project: r.job.Project, Job: r.job.ID, Platform: r.platform, Key: key,
		Commit: r.job.Commit, Attempt: r.job.Attempt}
	e, err := s.snapshots.PutPending(cand, http.MaxBytesReader(c.w, c.r.Body, limit+1), limit, sha)
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, snapstore.ErrTooLarge), errors.As(err, &maxErr):
		return nil, tooLarge
	case err != nil:
		return nil, snapshotError(err)
	}
	s.log.Info("snapshot candidate stored", "project", r.job.Project, "platform", r.platform, "key", key[:12], "bytes", e.Size, "job", r.job.ID)
	return api.SnapshotPutResult{Created: true}, nil
}

// settleSnapshots publishes or drops the candidates whose job has ended: a job that passed (not
// from the test-result cache) and, for a shard, whose group passed, publishes those of its final
// attempt; any other end drops them. Candidates of jobs still running wait, at most
// pendingMaxAge.
func (s *Server) settleSnapshots(ctx context.Context) {
	pending, err := s.snapshots.Pending()
	if err != nil {
		s.log.Error("snapshots: listing candidates", "err", err)
		return
	}
	for _, pj := range pending {
		publish, wait, j := s.snapshotVerdict(ctx, pj)
		switch {
		case wait && s.now().Sub(pj.Since) < pendingMaxAge:
			continue
		case publish:
			es, err := s.snapshots.Publish(pj.Org, pj.Project, pj.Job, j.Attempt)
			if err != nil {
				s.log.Error("snapshots: publishing", "project", pj.Project, "job", pj.Job, "err", err)
			}
			for _, e := range es {
				s.log.Info("snapshot published", "project", pj.Project, "platform", e.Platform, "key", e.Key[:12], "bytes", e.Size, "job", pj.Job)
			}
			s.retainSnapshots(ctx, pj.Org, pj.Project)
		default:
			s.snapshots.Discard(pj.Org, pj.Project, pj.Job)
			s.log.Info("snapshot candidates dropped", "project", pj.Project, "job", pj.Job, "state", j.State)
		}
		if j.ID != "" {
			s.releaseClaims(pj.Org, j)
		}
	}
}

// snapshotVerdict says whether a job's candidates are published (its job and group passed),
// wait (one of them is still active) or are dropped.
func (s *Server) snapshotVerdict(ctx context.Context, pj snapstore.PendingJob) (publish, wait bool, j api.Job) {
	j, err := s.store.Job(ctx, pj.Org, pj.Job)
	if err != nil {
		return false, !api.IsCode(err, api.CodeNotFound), j
	}
	if !api.Final(j.State) {
		return false, true, j
	}
	if j.State != api.StatePassed || j.CachedFrom != "" || j.Spec.Snapshots == nil || !j.Spec.Snapshots.Write {
		return false, false, j
	}
	if j.Group == "" {
		return true, false, j
	}
	g, err := s.store.Group(ctx, pj.Org, j.Group)
	if err != nil {
		return false, !api.IsCode(err, api.CodeNotFound), j
	}
	if !api.Final(g.State) {
		return false, true, j
	}
	if g.State != api.StatePassed {
		return false, false, j
	}
	for _, sj := range g.Jobs {
		if sj.ID == j.ID {
			return true, false, j
		}
	}
	return false, false, j // a shard retried since: its newer job counts
}

// retainSnapshots keeps a project's entries within its snapshots block (keep per platform, ttl);
// a project without one, or gone, keeps none.
func (s *Server) retainSnapshots(ctx context.Context, org, project string) {
	keep, ttl := 0, time.Duration(0)
	if p, err := s.store.Project(ctx, org, project); err == nil {
		if _, k, t, ok := store.SnapshotLimits(p.Spec); ok {
			keep, ttl = k, t
		}
	} else if !api.IsCode(err, api.CodeUnknownProject) && !api.IsCode(err, api.CodeNotFound) {
		s.log.Error("snapshots: retention", "project", project, "err", err)
		return
	}
	n, err := s.snapshots.Retain(org, project, keep, ttl)
	if err != nil {
		s.log.Error("snapshots: retention", "project", project, "err", err)
	}
	if n > 0 {
		s.log.Info("snapshots: removed old entries", "project", project, "entries", n)
	}
}

// retainAllSnapshots settles candidates and applies every project's retention (hourly).
func (s *Server) retainAllSnapshots(ctx context.Context, org string) {
	s.settleSnapshots(ctx)
	projects, err := s.snapshots.Projects(org)
	if err != nil {
		s.log.Error("snapshots: retention", "err", err)
		return
	}
	for _, p := range projects {
		s.retainSnapshots(ctx, org, p)
	}
}

func (s *Server) snapshotsList(c *call) (any, error) {
	return s.snapshots.Summaries(c.org(), c.r.URL.Query().Get("project"))
}

func (s *Server) snapshotsDelete(c *call) (any, error) {
	var req api.SnapshotDeleteRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if req.Project == "" {
		return nil, api.E(api.CodeBadRequest, "snapshots.list", "project is required")
	}
	platform := req.Platform
	if platform != "" && api.PlatformOf(api.PlatformSlug(platform)) == "" {
		return nil, api.E(api.CodeBadRequest, "", "platform %q: want linux/amd64 or linux/arm64", platform)
	}
	n, err := s.snapshots.Delete(c.org(), req.Project, platform, req.Key)
	if err != nil {
		return nil, snapshotError(err)
	}
	if n > 0 {
		s.log.Info("snapshots deleted", "project", req.Project, "platform", platform, "entries", n, "by", c.p.Name)
	}
	return api.SnapshotDeleteResult{Removed: n}, nil
}

// snapshotsCheck reports the disk the snapshot caches take.
func (s *Server) snapshotsCheck() api.Check {
	used, err := s.snapshots.Usage()
	if err != nil {
		return api.Check{Name: "snapshots", OK: false, Detail: err.Error(), Next: "check " + s.snapshots.Dir()}
	}
	return api.Check{Name: "snapshots", OK: true, Detail: "snapshot caches take " + api.FormatSize(used) + " in " + s.snapshots.Dir()}
}
