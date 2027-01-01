// Package api is Pitlane's wire contract: the types every HTTP endpoint, MCP tool and CLI command
// exchanges. The server, the machine agent and every client import it; nothing else defines wire shapes.
package api

import "time"

// DefaultOrg is the org of a server's resources. Every resource carries an org.
const DefaultOrg = "default"

// Job states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StatePassed    = "passed"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
	StateWithdrawn = "withdrawn"
	StateLost      = "lost"
	StateError     = "error"
)

// Final reports whether a job state is terminal.
func Final(state string) bool {
	switch state {
	case StatePassed, StateFailed, StateCancelled, StateWithdrawn, StateLost, StateError:
		return true
	}
	return false
}

// Failed reports whether a final state is a failure: failed, error or lost.
func Failed(state string) bool {
	return state == StateFailed || state == StateError || state == StateLost
}

// LatestOf is the latest of a job's created, started and finished times.
func LatestOf(created time.Time, started, finished *time.Time) time.Time {
	t := created
	for _, u := range []*time.Time{started, finished} {
		if u != nil && u.After(t) {
			t = *u
		}
	}
	return t
}

// Token scopes, lowest first: read (view everything a submit token can view, change nothing),
// submit, operate, admin; each implies the ones below it. machine stands alone.
const (
	ScopeRead    = "read"
	ScopeSubmit  = "submit"
	ScopeOperate = "operate"
	ScopeAdmin   = "admin"
	ScopeMachine = "machine"
	ScopeNone    = ""    // public endpoints (/healthz, machine join with a code)
	ScopeAny     = "any" // any valid token or web session (session.me)
)

// ---- sessions (web UI) ----

// Web sessions: POST /v1/session exchanges a token for an HttpOnly cookie. The cookie then
// authenticates /v1 like a bearer token; state-changing requests also send the session's CSRF
// token in HeaderCSRF and must come from the same origin.
// Over https (TLS, or ui_listen behind a tunnel) the cookie is SecureSessionCookie: Secure,
// Path=/, no Domain, so the browser binds it to this host.
const (
	SessionCookie       = "pitlane_session"
	SecureSessionCookie = "__Host-pitlane_session"
	HeaderCSRF          = "X-Pitlane-CSRF"
)

// LoginRequest is what session.create takes.
type LoginRequest struct {
	Token string `json:"token"`
}

// SessionInfo is this browser's web session (session.get, session.create).
type SessionInfo struct {
	User      string    `json:"user"`   // the token's name, or the person's email (Via)
	Scopes    []string  `json:"scopes"` // the token's scopes, or the scope serve.yaml maps the person to
	CSRF      string    `json:"csrf"`   // send as X-Pitlane-CSRF on every state-changing request
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Via names the authenticating proxy (e.g. "Cloudflare Access") when the person was logged
	// in by it rather than with a token; LogoutURL then ends the proxy's session.
	Via       string `json:"via,omitempty"`
	LogoutURL string `json:"logout_url,omitempty"`
	// People: this login may call people operations (approvals.decide): a person's proxy
	// identity, or any web session where no proxy login is configured.
	People bool `json:"people,omitempty"`
	// DecideHint says where this login can decide instead, when it may not (People false).
	DecideHint string `json:"decide_hint,omitempty"`
}

// Me is who is calling (session.me).
type Me struct {
	Name    string   `json:"name"`              // token name
	Scopes  []string `json:"scopes"`            // token scopes
	Kind    string   `json:"kind"`              // "token", "machine" or "person" (auth "proxy")
	Machine string   `json:"machine,omitempty"` // the machine, for machine tokens
	Auth    string   `json:"auth"`              // "bearer", "session" (web UI cookie) or "proxy"
	Via     string   `json:"via,omitempty"`     // the authenticating proxy, for auth "proxy"
}

// ---- projects (configuration as data) ----

// Cost is what a job takes from a machine while it runs. Memory is a size string ("6GiB", "512MiB").
type Cost struct {
	CPUs   float64 `json:"cpus" yaml:"cpus"`
	Memory string  `json:"memory" yaml:"memory"`
	Class  string  `json:"class,omitempty" yaml:"class,omitempty"`
}

// Service is a sidecar container started on the job's private network, reachable by its name.
// Cost limits the service container (class is not allowed); nil means DefaultServiceCost. A
// service's cost counts toward the job's cost when the scheduler fits the job on a machine.
// Ready, when set, holds the job container back until the service passes its check. Caches are
// named volumes mounted into the service container (name -> path); a shared cache name means the
// same volume as the project's cache of that name.
type Service struct {
	Image string `json:"image,omitempty" yaml:"image,omitempty"`
	// Build builds the service's image from the repository instead (one of image and build).
	Build   *ImageBuildSpec   `json:"build,omitempty" yaml:"build,omitempty"`
	Env     map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Command []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Cost    *Cost             `json:"cost,omitempty" yaml:"cost,omitempty"`
	Ready   *Ready            `json:"ready,omitempty" yaml:"ready,omitempty"`
	Caches  map[string]Cache  `json:"caches,omitempty" yaml:"caches,omitempty"`
	// ImageBuild is Build frozen into a job spec at submit; never part of a project spec.
	ImageBuild *ImageBuild `json:"image_build,omitempty" yaml:"-"`
}

// Ready is a service's readiness check. Exactly one of TCP, HTTP and Command is set:
//   - TCP: a TCP connect to the service's name on this port succeeds;
//   - HTTP: a GET of this URL from inside the service's network namespace (so localhost is the
//     service) answers 2xx;
//   - Command: this command, run in the service container (docker exec), exits 0.
//
// The agent checks every Interval (default 1s, at least 100ms) until the check passes or Timeout
// (default 60s) has passed since the service started, or the service exits; then the job ends in
// state error.
type Ready struct {
	TCP      int      `json:"tcp,omitempty" yaml:"tcp,omitempty"`
	HTTP     string   `json:"http,omitempty" yaml:"http,omitempty"`
	Command  []string `json:"command,omitempty" yaml:"command,omitempty"`
	Timeout  string   `json:"timeout,omitempty" yaml:"timeout,omitempty"`   // Go duration, default 60s
	Interval string   `json:"interval,omitempty" yaml:"interval,omitempty"` // Go duration, default 1s, at least 100ms
}

// Readiness defaults and the shortest interval between probes.
const (
	DefaultReadyTimeout  = "60s"
	DefaultReadyInterval = "1s"
	MinReadyInterval     = 100 * time.Millisecond
)

// WithDefaults returns a copy of r with Timeout and Interval filled in.
func (r Ready) WithDefaults() Ready {
	r.Command = append([]string(nil), r.Command...)
	if r.Timeout == "" {
		r.Timeout = DefaultReadyTimeout
	}
	if r.Interval == "" {
		r.Interval = DefaultReadyInterval
	}
	return r
}

// DefaultServiceCost limits a service container that declares no cost.
var DefaultServiceCost = Cost{CPUs: 0.5, Memory: "512MiB"}

// EffectiveCost is the service's cost, or DefaultServiceCost when it declares none.
func (s Service) EffectiveCost() Cost {
	if s.Cost == nil {
		return DefaultServiceCost
	}
	return *s.Cost
}

type ScopeSpec struct {
	// Image or Build replace the project's image or build for this scope.
	Image        string             `json:"image,omitempty" yaml:"image,omitempty"`
	Build        *ImageBuildSpec    `json:"build,omitempty" yaml:"build,omitempty"`
	Command      string             `json:"command,omitempty" yaml:"command,omitempty"`
	AllowCommand bool               `json:"allow_command,omitempty" yaml:"allow_command,omitempty"`
	Cost         Cost               `json:"cost" yaml:"cost"`
	Requires     []string           `json:"requires,omitempty" yaml:"requires,omitempty"`
	Services     map[string]Service `json:"services,omitempty" yaml:"services,omitempty"`
	Env          map[string]string  `json:"env,omitempty" yaml:"env,omitempty"`
	Caches       map[string]Cache   `json:"caches,omitempty" yaml:"caches,omitempty"`   // added to the project's caches (same name: the scope's entry wins)
	Timeout      string             `json:"timeout,omitempty" yaml:"timeout,omitempty"` // Go duration, default the project's
	// Preemptible jobs may be stopped and requeued for a higher-priority job (architecture §3).
	Preemptible bool `json:"preemptible,omitempty" yaml:"preemptible,omitempty"`
	// Shards fans every run of the scope out into this many shard jobs (2 to MaxShards) that
	// run at once, each with PITLANE_SHARD (1..N) and PITLANE_SHARDS (N) in its env. A
	// submission may ask for fewer (SubmitRequest.Shards).
	Shards int `json:"shards,omitempty" yaml:"shards,omitempty"`
	// ShardCost is what one shard takes (cpus and memory; the class stays the scope's), when
	// that is less than the whole scope's cost. Default: Cost.
	ShardCost *Cost `json:"shard_cost,omitempty" yaml:"shard_cost,omitempty"`
	Cache     *bool `json:"cache,omitempty" yaml:"cache,omitempty"`
	// Snapshots gives the scope's jobs the project's snapshot cache: "read" mounts the entries
	// read-only; "write" also lets a trusted producer leave new ones (ProjectSpec.Snapshots).
	Snapshots string `json:"snapshots,omitempty" yaml:"snapshots,omitempty"`
}

// ProjectSpec is what `projects.apply` takes, as JSON or YAML (also the .pitlane.yml overlay).
type ProjectSpec struct {
	Project string `json:"project" yaml:"project"`
	// Image is pulled; Build builds the image from the repository at the job's commit instead.
	// Exactly one of them, here or on every scope.
	Image      string               `json:"image,omitempty" yaml:"image,omitempty"`
	Build      *ImageBuildSpec      `json:"build,omitempty" yaml:"build,omitempty"`
	Caches     map[string]Cache     `json:"caches,omitempty" yaml:"caches,omitempty"` // name -> absolute path in the job container
	Env        map[string]string    `json:"env,omitempty" yaml:"env,omitempty"`
	Setup      []string             `json:"setup,omitempty" yaml:"setup,omitempty"`
	Timeout    string               `json:"timeout,omitempty" yaml:"timeout,omitempty"`         // default 1h
	OutputsMax string               `json:"outputs_max,omitempty" yaml:"outputs_max,omitempty"` // default 1MiB
	Scopes     map[string]ScopeSpec `json:"scopes" yaml:"scopes"`
	// VCS connects the project to its repository host for the Work view (work.list,
	// releases.next). Optional.
	VCS *VCSSpec `json:"vcs,omitempty" yaml:"vcs,omitempty"`
	// Issues configures the project's issues: their key and who reads them. Optional: every
	// project has issues.
	Issues *IssuesSpec `json:"issues,omitempty" yaml:"issues,omitempty"`
	// Snapshots configures the project's snapshot cache (scopes opt in with `snapshots:`).
	Snapshots *SnapshotSpec `json:"snapshots,omitempty" yaml:"snapshots,omitempty"`
	// Warm names the scope that fills a prepared disk for the project's cloud workers. Optional.
	Warm *WarmSpec `json:"warm,omitempty" yaml:"warm,omitempty"`
	// Screens lets screens.capture take screenshots of the project on a screens machine. Optional.
	Screens *ScreensSpec `json:"screens,omitempty" yaml:"screens,omitempty"`
}

// WarmSpec is a project's warm-up for cloud workers (ProjectSpec.Warm). Scope runs once, as the
// only job of a machine of its own, at a commit that passed on the trusted ref; what it leaves on
// that machine's disk (images, caches, the snapshot copy, and the git mirror with KeepMirror) is
// what a prepared disk holds. Providers that cannot prepare disks ignore it.
type WarmSpec struct {
	Scope string `json:"scope" yaml:"scope"`
	// KeepMirror keeps the git mirror on the disk, so a worker's first checkout fetches only what
	// is new. Off by default: the mirror holds the history of every commit up to the build's.
	KeepMirror bool `json:"keep_mirror,omitempty" yaml:"keep_mirror,omitempty"`
}

type Project struct {
	Org       string      `json:"org"`
	Name      string      `json:"name"`
	Version   int         `json:"version"`
	Spec      ProjectSpec `json:"spec"`
	AppliedBy string      `json:"applied_by"`
	AppliedAt time.Time   `json:"applied_at"`
}

type ApplyRequest struct {
	Spec ProjectSpec `json:"spec"`
	// YAML is the spec as YAML (the form `pitlane projects apply` reads), parsed by the server the
	// same way; give it instead of spec. A top-level `limits:` is ignored (see ApplyResult.Note).
	YAML   string `json:"yaml,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
}

type ApplyResult struct {
	Project Project `json:"project"` // the new (or, on a dry run, would-be) version
	Changed bool    `json:"changed"`
	Diff    string  `json:"diff"` // unified diff of the YAML form against the current version
	DryRun  bool    `json:"dry_run"`
	Note    string  `json:"note,omitempty"` // e.g. that `limits:` in the YAML was not applied
}

// ProjectVersion is one entry of projects.history: the version, its spec as YAML, and the
// unified diff against the version before it (empty for the first).
type ProjectVersion struct {
	Project
	YAML string `json:"yaml"`
	Diff string `json:"diff"`
}

type RollbackRequest struct {
	Version int `json:"version"`
}

// Settings are the server-wide knobs, managed as a resource (admin).
type Settings struct {
	Limits      map[string]int `json:"limits"`       // class -> max running jobs of that class on each machine
	LeaseTTL    string         `json:"lease_ttl"`    // default "30s"
	MaxAttempts int            `json:"max_attempts"` // default 2
	// LogMax caps one job's stored log (all attempts). Log bytes past it are dropped, once marked
	// with a "[pitlane] log truncated" line; the server's own lines are still written. Default "32MiB".
	LogMax string `json:"log_max"`
	// Retention is how long finished jobs (row, log, outputs) and unreferenced mirror commits are
	// kept, e.g. "30d" or "720h"; "0" keeps them forever. Default "30d".
	Retention string `json:"retention"`
	// OutputsRetention deletes finished jobs' outputs sooner than the jobs themselves, e.g. "7d".
	// Those of a passed job stay at least CacheTTL, while it may answer later jobs. Default "0":
	// outputs are kept as long as the job.
	OutputsRetention string `json:"outputs_retention"`
	// ReserveAfter is how long the first queued job may wait before one machine stops taking jobs
	// queued behind it, so it is not starved by smaller jobs (architecture §3), when the jobs it
	// waits on have neither an estimate nor a timeout; "0" disables. Default "10m".
	ReserveAfter string `json:"reserve_after"`

	// Smart scheduling (architecture §3). A zero value takes the default; each field says how
	// to turn its behaviour off.

	// StarveAfter is how long a job may wait before it is served in order within its priority,
	// ahead of fair share, packing and backfill. Default "10m"; "0" turns it off.
	StarveAfter string `json:"starve_after"`
	// ProfileWindow is how many recent measured runs of a scope its learned estimate uses (memory
	// from those that passed or failed, CPU and duration from those that passed).
	// Default 20; -1 turns learning off (declared costs only).
	ProfileWindow int `json:"profile_window"`
	// MemoryHeadroom multiplies the p90 of measured peak memory. Default 1.2; at least 1.
	MemoryHeadroom float64 `json:"memory_headroom"`
	// MemoryLimitFactor sets each container's hard memory limit of a job scheduled below its
	// declared memory: the job's scheduling memory times this, never above the container's
	// declared limit. A job killed for memory below its declared limit runs again at its declared cost,
	// and that attempt does not count. Default (absent) 1.5; 0 keeps the declared limit; else
	// between 1 and 10.
	MemoryLimitFactor *float64 `json:"memory_limit_factor"`
	// CPUOvercommit lets the CPU of scheduled jobs add up to this multiple of a machine's
	// budget. Memory is never overcommitted. Default 1.25; 1 turns it off.
	CPUOvercommit float64 `json:"cpu_overcommit"`
	// PackWindow is how many fitting jobs, in serving order, a machine chooses among by fit.
	// Default 8; 1 takes the first job that fits.
	PackWindow int `json:"pack_window"`
	// HoldMax is the longest a job is held back for a better machine. Default "15s"; "0" never
	// holds a job back.
	HoldMax string `json:"hold_max"`
	// FairHalflife is the half-life of each requester's recorded CPU-seconds; within a
	// priority, the requester with the least goes first. Default "1h"; "0" turns fair share off.
	FairHalflife string `json:"fair_halflife"`
	// PreemptAfter is how long a higher-priority job waits before preemptible jobs are stopped
	// to make room for it. Default "2m"; "0" turns preemption off.
	PreemptAfter string `json:"preempt_after"`
	// Backfill limits backfill on the machine a waiting big job will use to jobs predicted to
	// end before it can start. Default "on"; "off" falls back to the reserve_after rule only.
	Backfill string `json:"backfill"`

	// Images built from the repository (architecture §4, Images).

	// BuildTimeout bounds one image build on a machine; it does not count against the job's
	// timeout. Default "30m".
	BuildTimeout string `json:"build_timeout"`
	// ImageMax caps one uploaded image (a docker-save tar). Default "8GiB".
	ImageMax string `json:"image_max"`
	// ImageRetention keeps images used (submitted, built or loaded) within it; older ones go,
	// except the newest ImageKeep keys of each project. Default "14d"; "0" keeps every image.
	ImageRetention string `json:"image_retention"`
	// ImageKeep is how many of the newest image keys of each project on each platform are kept
	// whatever their age.
	// Default 3.
	ImageKeep int `json:"image_keep"`
	// ImagesTotalMax caps the disk all stored images take together: past it, the least recently
	// used go first (never one an unfinished job needs). Default "50GiB"; "0" no cap.
	ImagesTotalMax string `json:"images_total_max"`
	// CacheSyncMax caps the disk all synced cache entries take together (architecture §4,
	// Caches): past it, the least recently used go first. Default "20GiB"; "0" no cap.
	CacheSyncMax string `json:"cache_sync_max"`
	// CacheEntryMax caps one uploaded cache entry. Default "1GiB".
	CacheEntryMax string `json:"cache_entry_max"`
	// BuildLabels limits who builds images: only machines with every one of these labels get a
	// build lease (others load what they build). Empty: any machine.
	BuildLabels []string `json:"build_labels,omitempty"`
	// RespectHostMemory keeps a job off a machine whose host has less memory available than the
	// job's scheduling memory, by its latest host sample (machine.stats) less what Pitlane's
	// running jobs there may still grow into: the machine's other work counts too. Default "on";
	// "off" counts the budget only. Machines without a recent sample, and macOS machines (jobs
	// run in a VM), are not held back.
	RespectHostMemory string `json:"respect_host_memory"`
	// QuietExtra lets the machines it names run one more job of its class past the class limit,
	// while their hosts are otherwise quiet. Absent (the default): off.
	QuietExtra *QuietExtra `json:"quiet_extra,omitempty"`

	// Approvals (architecture, "Approvals").

	// AttachmentMax caps one uploaded attachment (an image or a video). Default "25MiB".
	AttachmentMax string `json:"attachment_max"`
	// AttachmentsProjectMax caps the attachments of one project together; an upload past it is
	// refused (stored evidence is never evicted). Default "2GiB"; "0" no cap.
	AttachmentsProjectMax string `json:"attachments_project_max"`
	// AttachmentsTotalMax caps every project's attachments together, like
	// AttachmentsProjectMax. Default "10GiB"; "0" no cap.
	AttachmentsTotalMax string `json:"attachments_total_max"`
	// ApprovalRetention: an approval decided longer ago, or whose pull request closed or merged
	// longer ago, is deleted with its history and attachments. Default "14d"; "0" keeps them.
	ApprovalRetention string `json:"approval_retention"`
	// JoinRequests lets a machine without a join code ask to join, for an admin to approve
	// (machines.request). Default "on"; "off" refuses such requests (join_requests_disabled).
	JoinRequests string `json:"join_requests"`
	CacheTTL     string `json:"cache_ttl"`
	// AgentUpgrades rolls the server's release (pitlane release fetch) out to machines whose
	// agents run an older one, UpgradeParallel machines at a time (default 1): each finishes its
	// running jobs first and takes no new ones meanwhile. Default "on"; "off" cancels upgrades not
	// yet installing and starts none.
	AgentUpgrades   string `json:"agent_upgrades"`
	UpgradeParallel int    `json:"upgrade_parallel"`
	// MinFreeDisk is the free disk a machine keeps for jobs: below it (the disk its jobs fill, by
	// its latest host sample) it takes no new jobs, and its agent prunes its unused volumes and
	// images early. Default "15GiB"; "0" turns it off.
	MinFreeDisk string `json:"min_free_disk"`
	// InfraRetries is how many more times a job that hit an infrastructure error (its machine's
	// container runtime, image or service start failed before its command ran; Report.Infra) is
	// run again automatically, each time on a machine that has not failed it so. Absent: 2; 0
	// turns it off. Such retries do not count against max_attempts.
	InfraRetries *int `json:"infra_retries"`
}

// QuietExtra is the quiet_extra setting: on each of Machines, a job of Class may start past the
// class limit in force there, as long as the machine runs fewer than Max of the class and its
// host's latest sample (at most HostStatsStale old) has load1 below Load1Below and, once the
// job's scheduling memory is taken from what the host has left (as respect_host_memory counts
// it), at least HostFreeAfter free. A class whose limit is 0 stays held.
type QuietExtra struct {
	Class         string   `json:"class"`
	Machines      []string `json:"machines"`
	Max           int      `json:"max"`
	Load1Below    float64  `json:"load1_below"`
	HostFreeAfter string   `json:"host_free_after"`
}

// DefaultInfraRetries is the infra_retries setting when absent.
const DefaultInfraRetries = 2

// ---- jobs ----

// SubmitRequest queues a job. The commit must already be in the server's mirror (git.upload).
type SubmitRequest struct {
	Project string            `json:"project"`
	Scope   string            `json:"scope"`
	Commit  string            `json:"commit"`            // full object name
	Command string            `json:"command,omitempty"` // only for allow_command scopes
	Env     map[string]string `json:"env,omitempty"`     // extra env, on top of project and scope env
	Labels  map[string]string `json:"labels,omitempty"`
	// Title and Description say what the job is for, usually written by the agent that submits it:
	// one line (at most TitleMax characters, trimmed) and markdown (at most DescriptionMax bytes).
	// People see them in the UI and agents in jobs.get; neither is part of the dedupe key.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Branch and Repo say where the commit comes from: the checkout's branch and its origin
	// remote without credentials (host/owner/name). The CLI fills them; not part of the dedupe key.
	Branch    string  `json:"branch,omitempty"`
	Repo      string  `json:"repo,omitempty"`
	Priority  int     `json:"priority,omitempty"`
	DedupeKey *string `json:"dedupe_key,omitempty"` // nil = default; "" = never join
	Handoff   bool    `json:"handoff,omitempty"`    // may be withdrawn; implies no dedupe
	IfIdle    bool    `json:"if_idle,omitempty"`    // refuse (code no_idle_machine) unless a matching machine waits now
	// Preemptible lets the job be stopped and requeued for a higher-priority job (also set
	// when its scope is preemptible).
	Preemptible bool   `json:"preemptible,omitempty"`
	RequestID   string `json:"request_id,omitempty"` // idempotency key
	// Shards runs the scope as this many shards: at most the scope's shards, or MaxShards for a
	// scope that declares none; 1 runs one plain job. 0: the scope's own.
	Shards  int  `json:"shards,omitempty"`
	NoCache bool `json:"no_cache,omitempty"`
	// SupersedeKey (e.g. "branch=fix-login session=s1"): a new submission cancels the
	// submitter's older queued jobs with the same key, project, scope, command and extra env,
	// whatever their commits. Running jobs finish, and so do jobs another token or session joined.
	// "" supersedes nothing; hand-offs never.
	SupersedeKey string `json:"supersede_key,omitempty"`
	// SnapshotPrime asks for a trusted snapshot producer (operate scope or above): the job may
	// write the snapshot cache even when the project has no vcs to vouch for its commit. With
	// vcs, the commit must still be on the trusted ref. It never joins another job and never
	// hits the test-result cache, and it is refused with env of its own.
	SnapshotPrime bool `json:"snapshot_prime,omitempty"`
}

// SubmitResult is the job submitted, or, for a sharded run, its group (Job is then empty: a
// client that does not know groups fails instead of following one shard).
type SubmitResult struct {
	Job    Job    `json:"job"`
	Joined bool   `json:"joined"` // an identical active job (or group) existed and is returned instead
	Group  *Group `json:"group,omitempty"`
	// Superseded lists the older queued jobs this submission cancelled (SubmitRequest.SupersedeKey).
	Superseded []string `json:"superseded,omitempty"`
}

// JobSpec is the frozen, resolved description a machine runs.
type JobSpec struct {
	// Image is the image to pull, or for a build the repository of its tag (ImageRepo); the
	// tag's key depends on the machine's platform (ImageBuild.Tag).
	Image string `json:"image"`
	// ImageBuild is set when the image is built from the repository (project or scope build).
	ImageBuild *ImageBuild        `json:"image_build,omitempty"`
	Caches     map[string]Cache   `json:"caches,omitempty"` // project + scope caches, merged
	Env        map[string]string  `json:"env,omitempty"`    // project + scope + submit env, merged
	Setup      []string           `json:"setup,omitempty"`
	Command    string             `json:"command"`
	Services   map[string]Service `json:"services,omitempty"`
	Cost       Cost               `json:"cost"`
	Requires   []string           `json:"requires,omitempty"`
	TimeoutSec int64              `json:"timeout_s"`
	OutputsMax int64              `json:"outputs_max"`
	// Preemptible is the scope's or the submission's preemptible flag, frozen.
	Preemptible bool `json:"preemptible,omitempty"`
	// Snapshots is the job's access to the project's snapshot cache; nil for none.
	Snapshots *JobSnapshots `json:"snapshots,omitempty"`
}

// Total is what the job takes from a machine: the job container's cost plus every service's
// (effective) cost. The scheduler fits jobs by Total; Cost alone limits the job container.
func (s JobSpec) Total() (cpus float64, memory int64) {
	cpus = s.Cost.CPUs
	memory, _ = ParseSize(s.Cost.Memory)
	for _, svc := range s.Services {
		c := svc.EffectiveCost()
		cpus += c.CPUs
		m, _ := ParseSize(c.Memory)
		memory += m
	}
	return cpus, memory
}

type Job struct {
	ID          string            `json:"id"`
	Org         string            `json:"org"`
	Seq         int64             `json:"seq"`
	Project     string            `json:"project"`
	Scope       string            `json:"scope"`
	Commit      string            `json:"commit"`
	ProjectVer  int               `json:"project_version"`
	Spec        JobSpec           `json:"spec"`
	Labels      map[string]string `json:"labels,omitempty"`
	Title       string            `json:"title,omitempty"`       // from the submitter (SubmitRequest.Title)
	Description string            `json:"description,omitempty"` // markdown, from the submitter
	Branch      string            `json:"branch,omitempty"`      // SubmitRequest.Branch
	Repo        string            `json:"repo,omitempty"`        // SubmitRequest.Repo
	Priority    int               `json:"priority"`
	DedupeKey   string            `json:"dedupe_key,omitempty"`
	Handoff     bool              `json:"handoff,omitempty"`
	// Group, Shard and Shards place a shard job in its group (SubmitResult.Group); empty or 0
	// for a plain job.
	Group       string     `json:"group,omitempty"`
	Shard       int        `json:"shard,omitempty"`
	Shards      int        `json:"shards,omitempty"`
	State       string     `json:"state"`
	Attempt     int        `json:"attempt"`
	Machine     string     `json:"machine,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	SubmittedBy string     `json:"submitted_by"` // token name
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	CancelReq   bool       `json:"cancel_requested,omitempty"`

	// Scheduling (architecture §3).
	Preemptible bool `json:"preemptible,omitempty"`
	PreemptReq  bool `json:"preempt_requested,omitempty"` // the machine was asked to stop it for a higher-priority job
	Preemptions int  `json:"preemptions,omitempty"`       // times it was preempted (not counted against max_attempts)
	// Phase is what a running job's attempt is doing, as its machine last reported: PhaseSetup,
	// PhaseServices or PhaseRunning. "" when the job is not running, or its machine does not say.
	Phase string `json:"phase,omitempty"`
	// OOMRetries is how many times it was killed for memory below its declared limit and
	// requeued (not counted against max_attempts). From then on it is scheduled at its declared
	// memory.
	OOMRetries int `json:"oom_retries,omitempty"`
	// InfraRetries is how many times it was run again after an infrastructure error (not counted
	// against max_attempts); InfraExcluded the machines that failed it so, which it no longer
	// goes to.
	InfraRetries  int      `json:"infra_retries,omitempty"`
	InfraExcluded []string `json:"infra_excluded,omitempty"`
	// WaitReason says why a queued job has not started, e.g. "needs 5 CPU", "held for #3".
	WaitReason string `json:"wait_reason,omitempty"`
	// EstimatedStart is when a queued job is predicted to start, if the running jobs' durations
	// are known.
	EstimatedStart *time.Time `json:"estimated_start,omitempty"`
	// EstimatedMachine is where it is predicted to start (with EstimatedStart).
	EstimatedMachine string `json:"estimated_machine,omitempty"`
	// Overflow is set while cloud workers are on and no machine of the org's own is predicted
	// to start it before it has waited scale_up_when_wait_exceeds (or none could run it): it
	// may start a cloud worker. (A worker that is up takes any job it can run.)
	Overflow bool `json:"overflow,omitempty"`
	// OwnWaitS is, for an overflow job, how many seconds it would wait for the org's own
	// machines in all, the time it waited so far included; 0 when none of them could run it.
	OwnWaitS float64 `json:"own_wait_s,omitempty"`
	// SchedCost is what the scheduler counts the job as taking: min(declared, estimate), with a
	// floor. Frozen when the job is leased; the container limit stays the declared cost.
	SchedCost *Resources `json:"sched_cost,omitempty"`
	Estimate  *Estimate  `json:"estimate,omitempty"` // the learned estimate for its scope, if any
	Usage     *JobUsage  `json:"usage,omitempty"`    // what the last attempt measured
	// Image says where the last attempt's built image came from (jobs whose image is built).
	Image *JobImage `json:"image,omitempty"`

	Fingerprint string `json:"fingerprint,omitempty"`
	CachedFrom  string `json:"cached_from,omitempty"`
	// Flaky: a job with the same fingerprint ran with the opposite result (one passed, the other
	// failed), so the result does not follow from the inputs alone. A cache hit of such a pass carries it too.
	Flaky bool `json:"flaky,omitempty"`
	// Pin is the machine the server pinned the job to (it runs there only, and that machine
	// runs nothing else), "" for none.
	Pin string `json:"pin,omitempty"`
	// RetryOf is the job this one runs again (jobs.retry, groups.retry), "" for none.
	RetryOf string `json:"retry_of,omitempty"`

	// ProfileKey is the usage profile its runs feed (project/scope[/command hash]). Internal to
	// the server: the store reads it with the job and uses it to annotate; not part of the API.
	ProfileKey string `json:"-"`
}

// Limits of the job context fields.
const (
	TitleMax       = 120     // characters
	BranchMax      = 255     // bytes, also for Repo
	DescriptionMax = 8 << 10 // bytes
)

// JobFilter selects jobs for list and bulk cancel. Labels match all given key=value pairs.
type JobFilter struct {
	States  []string          `json:"states,omitempty"`
	Project string            `json:"project,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
	Pin     string            `json:"pin,omitempty"`   // only the jobs pinned to this machine (Job.Pin)
	Limit   int               `json:"limit,omitempty"` // default 100
	Before  int64             `json:"-"`               // jobs.list only: jobs with a lower seq than this
}

// ListedJob is the job as jobs.list?brief=true gives it: what a list shows of it. It has no
// description, dedupe key, fingerprint, usage or image, and its spec keeps only the command,
// the timeout and the costs (its services' included).
func ListedJob(j Job) Job {
	spec := JobSpec{Command: j.Spec.Command, Cost: j.Spec.Cost, TimeoutSec: j.Spec.TimeoutSec}
	if len(j.Spec.Services) > 0 {
		spec.Services = make(map[string]Service, len(j.Spec.Services))
		for name, svc := range j.Spec.Services {
			spec.Services[name] = Service{Cost: svc.Cost}
		}
	}
	j.Spec, j.Description, j.DedupeKey, j.Fingerprint, j.Usage, j.Image = spec, "", "", "", nil, nil
	return j
}

// LabelJob is the container label on what a machine's agent makes for one job (its containers
// and per-job volumes), the job's id; what outlives a job (mirror, caches, snapshots) lacks it.
const LabelJob = "dev.pitlane.job"

// LabelMirror is the volume label ("1") on a machine's git mirrors of a project, which hold the
// history of every commit it ran.
const LabelMirror = "dev.pitlane.mirror"

type CancelRequest struct {
	Reason string     `json:"reason,omitempty"`
	Filter *JobFilter `json:"filter,omitempty"` // bulk cancel (operate); ignored for /jobs/{id}/cancel
}

type CancelResult struct {
	Cancelled []string `json:"cancelled"` // ended now (were queued)
	Stopping  []string `json:"stopping"`  // running; their machine was asked to stop
}

// Log endpoint (GET /v1/jobs/{id}/log?offset=&wait_ms=) returns raw bytes with these headers.
const (
	HeaderState   = "X-Pitlane-State"
	HeaderAttempt = "X-Pitlane-Attempt"
	HeaderMachine = "X-Pitlane-Machine"
	HeaderLogSize = "X-Pitlane-Log-Size"
)

// ---- git relay ----

type NegotiateRequest struct {
	Commit string `json:"commit"`
}

type NegotiateResult struct {
	Present bool     `json:"present"` // the server's mirror has the commit; no upload needed
	Tips    []string `json:"tips"`    // recent commits the mirror has, to exclude from the bundle (<= 64)
}

// Upload: POST /v1/projects/{project}/git/upload, body = git bundle; the bundle's refs are fetched
// into the mirror. Result: which of the bundle's ref tips are now present.
type UploadResult struct {
	Commits []string `json:"commits"`
}

// ---- machines ----

type Budget struct {
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
	Jobs   int     `json:"jobs,omitempty" yaml:"jobs,omitempty"` // 0: no job limit
}

// WithOverride applies the CPU/memory pair and the job limit independently.
func (b Budget) WithOverride(set Budget) Budget {
	if set.CPUs > 0 {
		b.CPUs, b.Memory = set.CPUs, set.Memory
	}
	if set.Jobs > 0 {
		b.Jobs = set.Jobs
	}
	return b
}

type Invite struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	Labels    []string  `json:"labels,omitempty"` // suggested labels for the joining machine
}

type InviteRequest struct {
	TTL    string   `json:"ttl,omitempty"` // default "24h"
	Labels []string `json:"labels,omitempty"`
	// CPUs and Memory, when set, go into the install and join commands as the machine's budget
	// (--cpus, --memory); default: all CPUs and half the memory.
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
	// ShareLink is a Tailscale share link to the server machine, for a person whose machine is in
	// their own tailnet. It is not stored; it only goes into the gh install command.
	ShareLink string `json:"share_link,omitempty"`
}

// JoinRequest exchanges a one-time invite code for a machine token (no auth header).
type JoinRequest struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Budget   Budget   `json:"budget"`
	Labels   []string `json:"labels,omitempty"`
	Platform string   `json:"platform"` // e.g. darwin/arm64 (host), linux/arm64 (containers)
	Version  string   `json:"version"`
}

type JoinResult struct {
	Machine Machine `json:"machine"`
	Token   string  `json:"token"`
}

type Machine struct {
	Org  string `json:"org"`
	Name string `json:"name"`
	// Budget is the budget in force, the one the scheduler uses: MachineBudget with any
	// fields set in BudgetOverride. For a machine whose agent does not apply a budget set on the
	// server (ServerBudget false), the smaller of BudgetOverride and MachineBudget, per CPU and
	// memory: that agent still asks for work up to its own.
	Budget Budget `json:"budget"`
	// MachineBudget is the machine's own budget, from its agent config (--cpus, --memory, --jobs at
	// join), as it last reported it. BudgetOverride is a budget set on the server
	// (machines.set_budget): it wins until an admin resets it, whatever the machine reports.
	// Absent from servers older than this field; BudgetOverride is absent when none is set.
	MachineBudget  *Budget `json:"machine_budget,omitempty"`
	BudgetOverride *Budget `json:"budget_override,omitempty"`
	// ClassLimits are the class limits of this machine alone, class -> the most jobs of it
	// running here at once (0: it never takes the class): for a cloud worker its size's (cloud
	// config), with LimitsOverride over them. They stand in for the settings limits here, but a
	// class the settings hold (limit 0) stays held. LimitsOverride are the ones set on the server
	// (machines.set_budget limits). Absent when none.
	ClassLimits    map[string]int `json:"class_limits,omitempty"`
	LimitsOverride map[string]int `json:"limits_override,omitempty"`
	// ServerBudget is set when the machine's agent applies a budget set on the server: its last
	// lease poll said so (LeaseRequest.ServerBudget). False for older agents, and for one that has
	// not polled since its upgrade.
	ServerBudget bool `json:"server_budget,omitempty"`

	Labels   []string  `json:"labels"`
	Platform string    `json:"platform"`
	Version  string    `json:"version"`
	State    string    `json:"state"` // active | draining | paused
	Online   bool      `json:"online"`
	Waiting  bool      `json:"waiting"` // has an open lease poll right now
	Jobs     []string  `json:"jobs"`
	FreeCPUs float64   `json:"free_cpus"`
	FreeMem  int64     `json:"free_memory"`         // bytes
	FreeJobs *int      `json:"free_jobs,omitempty"` // remaining slots, absent without a job limit
	LastSeen time.Time `json:"last_seen"`
	// Upgrade is where the machine is in the rollout of the server's release (agent_upgrades),
	// absent when it is not upgrading. Kept in the server's memory: a restart forgets a waiting
	// machine until its next report.
	Upgrade *MachineUpgrade `json:"upgrade,omitempty"`
	// Host is the whole machine as its agent last reported it (machine.stats): Pitlane's jobs and
	// everything else running there. Absent until a sample arrives (older agents never send one;
	// the server keeps samples in memory only, so they refill after a restart).
	Host *HostStats `json:"host,omitempty"`
	// MinFreeDisk is the min_free_disk setting in force, bytes (absent when off). DiskState
	// compares the disk jobs fill (Host.DiskFree, a fresh sample) with it: "low" below twice the
	// floor, "critical" below it, when the machine takes no new jobs (running ones go on).
	// Absent while there is room or nothing fresh to compare.
	MinFreeDisk int64  `json:"min_free_disk,omitempty"`
	DiskState   string `json:"disk_state,omitempty"`
	// Unhealthy says why the machine's container runtime does not work (e.g. "Docker not
	// responding: ..."), by its latest fresh host sample: it takes no jobs until a check passes.
	// Absent while healthy, or with no fresh sample.
	Unhealthy string `json:"unhealthy,omitempty"`
	// InfraErrors counts its infrastructure errors in a row (Report.Infra), any jobs; a command
	// that starts resets it. Absent at 0.
	InfraErrors int `json:"infra_errors,omitempty"`
	// Quarantine is set after QuarantineAfter infrastructure errors in a row: it takes no jobs
	// until Quarantine.Until, then one trial job (Quarantine.Trial). Absent when not quarantined.
	Quarantine *Quarantine `json:"quarantine,omitempty"`
	// StateBy and StateAt are who last set its state (paused, resumed, drained) and when; absent
	// when nobody has since it joined.
	StateBy string     `json:"state_by,omitempty"`
	StateAt *time.Time `json:"state_at,omitempty"`
	// CloudWorker names the cloud worker the server started this machine as (cloud.status),
	// absent for the org's own machines. Set at join from the invite, never by the machine: the
	// scheduler ranks such a machine below the org's own.
	CloudWorker string `json:"cloud_worker,omitempty"`
}

// Quarantine is a machine kept from jobs after infrastructure errors in a row.
type Quarantine struct {
	Reason string    `json:"reason"` // the last infrastructure error
	Since  time.Time `json:"since"`
	// Until is when it gets one trial job: if that job's command starts, the quarantine lifts;
	// another infrastructure error doubles the wait (QuarantineFirst, at most QuarantineMax).
	Until time.Time `json:"until"`
	Wait  string    `json:"wait"` // the current wait, e.g. "15m"
	// Trial is set once Until has passed: its next job is the trial (taken while it runs no job).
	Trial bool `json:"trial,omitempty"`
}

// Quarantine thresholds: QuarantineAfter infrastructure errors in a row quarantine a machine for
// QuarantineFirst; each failed trial doubles that, up to QuarantineMax.
const (
	QuarantineAfter = 3
	QuarantineFirst = 15 * time.Minute
	QuarantineMax   = 2 * time.Hour
)

// The disk states of a machine (Machine.DiskState).
const (
	DiskLow      = "low"
	DiskCritical = "critical"
)

// DiskStateOf is a host sample's disk state under the floor min_free_disk: "" (room, no fresh
// measurement, or no floor), DiskLow or DiskCritical.
func DiskStateOf(h *HostStats, floor int64) string {
	switch {
	case h == nil || h.Stale || h.DiskFree == nil || floor <= 0:
		return ""
	case *h.DiskFree < floor:
		return DiskCritical
	case *h.DiskFree < 2*floor:
		return DiskLow
	}
	return ""
}

// HostStatsInterval is how often an agent reports its host (machine.stats), whether or not it
// polls for jobs. HostStatsStale is the age past which a sample no longer counts: the UI shows
// it as no recent stats and the scheduler ignores it.
const (
	HostStatsInterval = 15 * time.Second
	HostStatsStale    = 60 * time.Second
)

// HostStats is one sample of the whole machine, all of its work and not only Pitlane's. A field
// the agent could not read is absent, never guessed. On macOS jobs run in the container runtime's
// VM: the host fields describe the Mac, RuntimeCPUs and RuntimeMemTotal the VM that caps the jobs.
type HostStats struct {
	// SampledAt is when the server received the sample (the server's clock, so a machine's clock
	// skew does not matter). Stale is set when it is older than HostStatsStale.
	SampledAt time.Time `json:"sampled_at"`
	Stale     bool      `json:"stale,omitempty"`
	// CPUPercent is the whole machine's CPU use since the agent's previous sample, 0-100 of all
	// its logical CPUs (absent in an agent's first sample).
	CPUPercent *float64 `json:"cpu_percent,omitempty"`
	CPUs       int      `json:"cpus,omitempty"` // logical CPUs
	Load1      *float64 `json:"load1,omitempty"`
	Load5      *float64 `json:"load5,omitempty"`
	Load15     *float64 `json:"load15,omitempty"`
	// MemUsed is memory in use, bytes: on Linux MemTotal - MemAvailable (/proc/meminfo), so
	// reclaimable page cache counts as free; on macOS app, wired and compressed memory.
	MemTotal int64  `json:"mem_total,omitempty"`
	MemUsed  *int64 `json:"mem_used,omitempty"`
	// DiskTotal and DiskFree are the disk jobs fill, bytes: the volume holding the container
	// runtime's data (a local engine), or the runtime's own disk measured from a small container
	// when the runtime is a VM or another host (Docker Desktop, OrbStack, colima). DiskFree is
	// what an unprivileged user may still use; under WSL2 it is at most the Windows drive's free
	// space (HostDiskFree), since the distro's virtual disk grows into that drive. Absent when it
	// could not be measured. While measuring fails and the last measurement was below twice
	// min_free_disk, the agent keeps reporting that one.
	DiskTotal int64  `json:"disk_total,omitempty"`
	DiskFree  *int64 `json:"disk_free,omitempty"`
	// HostDiskTotal and HostDiskFree are the host's own volume when it is not the disk jobs fill,
	// bytes: the agent's work_dir when the runtime is a VM (the Mac's disk), or under WSL2 the
	// Windows drive holding the distro (/mnt/c). HostDiskName names it when the platform does
	// not ("Windows" under WSL2); absent otherwise.
	HostDiskTotal int64  `json:"host_disk_total,omitempty"`
	HostDiskFree  *int64 `json:"host_disk_free,omitempty"`
	HostDiskName  string `json:"host_disk_name,omitempty"`
	// RuntimeCPUs and RuntimeMemTotal size the container runtime when it is not this host (the
	// OrbStack or Docker Desktop VM on macOS): what jobs here are capped by.
	RuntimeCPUs     int   `json:"runtime_cpus,omitempty"`
	RuntimeMemTotal int64 `json:"runtime_mem_total,omitempty"`
	// AgentVersion and Upgrade are the agent's, not the host's: the version it runs and the
	// upgrade it was told about (machine.stats only; never in machines.list).
	AgentVersion string         `json:"agent_version,omitempty"`
	Upgrade      *UpgradeStatus `json:"upgrade,omitempty"`
	// Availability is set while the machine's owner keeps it from taking jobs (a pause, or
	// outside their schedule: availability.yaml on the machine).
	Availability *Availability `json:"availability,omitempty"`
	// RuntimeError is set while the agent's check of its container runtime fails (it then polls
	// for no jobs), e.g. "Docker not responding: ...". At most RuntimeErrorMax bytes.
	RuntimeError string `json:"runtime_error,omitempty"`
}

// RuntimeErrorMax bounds HostStats.RuntimeError.
const RuntimeErrorMax = 512

// Availability is why a machine takes no jobs by its owner's choice.
type Availability struct {
	State string     `json:"state"`           // paused | off_schedule
	Until *time.Time `json:"until,omitempty"` // when the schedule lets it take jobs again
}

// MemAvailable is the memory the host has left for new work, when the sample says so and jobs
// run on this host itself: not when they run in a VM (RuntimeMemTotal set), whose free memory
// the host's numbers do not show.
func (h HostStats) MemAvailable() (int64, bool) {
	if h.MemUsed == nil || h.MemTotal <= 0 || h.RuntimeMemTotal > 0 {
		return 0, false
	}
	return max(h.MemTotal-*h.MemUsed, 0), true
}

// ---- machine protocol (scope machine) ----

// LeaseRequest long-polls for a job that fits the machine's free capacity (computed by the server
// from the machine's budget and its running jobs). Budget/Labels update the machine's record.
type LeaseRequest struct {
	Budget  BudgetUpdate `json:"budget"`
	Labels  []string     `json:"labels,omitempty"`
	Running []string     `json:"running"` // job ids the agent is still running (lets the server spot drift)
	WaitMs  int64        `json:"wait_ms"` // <= 60000
	Version string       `json:"version"`
	// ServerBudget says the agent asks for work up to a budget set on the server (it learns it
	// from machine.stats) instead of its own Budget. Without it (older agents) the server counts
	// the machine at no more than its own budget, whatever is set on the server.
	ServerBudget bool `json:"server_budget,omitempty"`
}

// Lease is a job handed to a machine. 204 instead means nothing fit before wait_ms.
type Lease struct {
	Org         string            `json:"org,omitempty"` // the job's org; "" (older servers): DefaultOrg
	JobID       string            `json:"job_id"`
	LeaseID     string            `json:"lease_id"`
	Attempt     int               `json:"attempt"`
	Project     string            `json:"project"`
	Scope       string            `json:"scope"`
	Commit      string            `json:"commit"`
	Spec        JobSpec           `json:"spec"`
	Labels      map[string]string `json:"labels,omitempty"`
	HeartbeatMs int64             `json:"heartbeat_ms"`
	// LeaseTTLMs is the lease TTL when the lease was granted. A machine that has had no
	// successful heartbeat for this long stops the job without reporting it: by then the server
	// has requeued it. 0 (older servers) means 30 s.
	LeaseTTLMs int64 `json:"lease_ttl_ms,omitempty"`
	// SchedCost is what the server counts the job as taking on this machine, and CPUOvercommit
	// the CPU overcommit it schedules with. The machine keeps asking for work while the
	// scheduled cost of its jobs leaves room. Zero (older servers): the declared total.
	SchedCost     *Resources `json:"sched_cost,omitempty"`
	CPUOvercommit float64    `json:"cpu_overcommit,omitempty"`
	// MemoryLimitFactor is the memory_limit_factor setting: each container's hard memory limit
	// is SchedCost's memory times this, never above the container's declared limit. 0 (older servers,
	// or the setting off): the declared limit.
	MemoryLimitFactor float64 `json:"memory_limit_factor,omitempty"`
}

// The phases of a running attempt (Job.Phase), sent by the machine with each heartbeat (the
// phase query parameter of the log call).
const (
	PhaseSetup    = "setup"    // getting images (pull, load or build), fetching and checking out the commit
	PhaseServices = "services" // starting services and waiting for their readiness checks
	PhaseRunning  = "running"  // the command runs
)

// Phases lists the phases a machine may report, in order.
var Phases = []string{PhaseSetup, PhaseServices, PhaseRunning}

// LogReply answers POST /v1/jobs/{id}/attempt/log?lease=&offset=&mem=&phase= (raw body; empty = plain
// heartbeat). mem is the memory the job's containers use now: the server counts a running job
// as the larger of it and its scheduled memory, and admits a job only if what the running jobs
// hold plus its scheduling cost fits the budget.
type LogReply struct {
	Accepted int64 `json:"accepted"` // bytes of this attempt's log the server holds
	Cancel   bool  `json:"cancel"`
	// Preempt asks the machine to stop the job and report state "preempted"; the server
	// requeues it without counting the attempt.
	Preempt bool `json:"preempt,omitempty"`
}

type Report struct {
	State    string            `json:"state"` // passed | failed | cancelled | error | preempted | oom
	ExitCode *int              `json:"exit_code,omitempty"`
	Reason   string            `json:"reason,omitempty"`
	Outputs  map[string][]byte `json:"outputs,omitempty"`
	Usage    *JobUsage         `json:"usage,omitempty"` // measured usage of this attempt
	Image    *JobImage         `json:"image,omitempty"` // where the built image came from
	// Infra marks an error as the machine's, not the job's: it happened before the job's command
	// started (the container runtime, the helper or job image, the checkout, starting services)
	// and is not one the job causes itself (an image that does not exist, a failing build, a
	// service that never gets ready). The server runs such a job again on another machine
	// (infra_retries) and counts it toward the machine's quarantine. Only with state error.
	Infra bool `json:"infra,omitempty"`
	// NoStrike is set by the server, never sent: an infrastructure error that says nothing about
	// the machine's health (the server answered base_mismatch for this lease: the machine's
	// release may not build the job's image). The job goes to another machine all the same; the
	// machine's quarantine count is left alone.
	NoStrike bool `json:"-"`
}

// ---- tokens ----

type TokenRequest struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

type Token struct {
	Org       string    `json:"org"`
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
	Secret    string    `json:"token,omitempty"` // only in the create response
}

// ---- events, audit, usage ----

// Event types.
const (
	EvJobQueued          = "job.queued"
	EvJobStarted         = "job.started"
	EvJobRequeued        = "job.requeued"
	EvJobFinished        = "job.finished"
	EvJobCancelRequested = "job.cancel_requested"
	EvJobPrioritized     = "job.prioritized"
	EvJobPhase           = "job.phase" // a running attempt moved on (Job.Phase)
	EvMachineJoined      = "machine.joined"
	EvMachineState       = "machine.state"
	EvMachineRemoved     = "machine.removed"
	EvMachineBudget      = "machine.budget" // a budget was set on the server or reset (machines.set_budget)
	// A machine's disk for jobs fell below min_free_disk, and later had room again (above the
	// floor by DiskRecoverMargin, so a disk hovering at the floor does not flap).
	EvMachineDiskLow = "machine.disk_low"
	EvMachineDiskOK  = "machine.disk_ok"
	// A machine's container runtime stopped answering its agent's check, and answered again
	// (HostStats.RuntimeError; told once per change, kept across server restarts).
	EvMachineUnhealthy = "machine.unhealthy"
	EvMachineHealthy   = "machine.healthy"
	// A machine was quarantined after infrastructure errors in a row (again, with a longer wait,
	// when its trial job failed so too), and the quarantine lifted (a command started there, or
	// someone resumed it).
	EvMachineQuarantined   = "machine.quarantined"
	EvMachineUnquarantined = "machine.unquarantined"
	EvProjectApplied       = "project.applied"
	EvSettingsChanged      = "settings.changed"
	EvSavingsChanged       = "savings.changed" // savings.config_put
	// Cloud overflow: the config was put; a worker was started at a provider, its machine joined,
	// and it was removed (data: provider, size, reason, boot_s); a machine image was baked or a
	// bake failed (data: provider, release, image or error).
	EvCloudConfigChanged = "cloud.config_changed"
	EvCloudWorkerStarted = "cloud.worker_started"
	EvCloudWorkerJoined  = "cloud.worker_joined"
	EvCloudWorkerRemoved = "cloud.worker_removed"
	EvCloudBaked         = "cloud.baked"
	EvCloudWarmDropped   = "cloud.warm_dropped" // a prepared disk's version was deleted as broken, or late (in use when replaced or deleted) (data: provider, project, version, worker, cause, reason, s, boot_timeout)
	EvTokenCreated       = "token.created"
	EvTokenRevoked       = "token.revoked"
)

// Event is one line of the stream (SSE `GET /v1/events?since=`; `id:` is Seq) and of the audit log.
type Event struct {
	Seq     int64             `json:"seq"`
	Org     string            `json:"org"`
	Type    string            `json:"type"`
	At      time.Time         `json:"at"`
	Actor   string            `json:"actor,omitempty"` // token name that caused it; empty for the system
	JobID   string            `json:"job_id,omitempty"`
	Machine string            `json:"machine,omitempty"`
	Project string            `json:"project,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"` // the job's labels, so adapters filter without a lookup
	Data    map[string]any    `json:"data,omitempty"`   // state, exit_code, reason, attempt, version…
}

type Usage struct {
	Since      time.Time `json:"since"`
	Until      time.Time `json:"until"`
	Jobs       int       `json:"jobs"`
	JobSeconds float64   `json:"job_seconds"`
	CPUSeconds float64   `json:"cpu_seconds"` // cost.cpus x run time
	GiBSeconds float64   `json:"gib_seconds"` // cost.memory x run time
	LogBytes   int64     `json:"log_bytes"`
	Machines   int       `json:"machines"`
}

// ---- health ----

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	Next   string `json:"next,omitempty"`
	// Warn marks a passing check with something worth a look (e.g. declared costs far above
	// the measured ones); Next then says what to do.
	Warn bool `json:"warn,omitempty"`
}

type Doctor struct {
	Checks []Check `json:"checks"`
}

// AllStates lists every job state, in lifecycle order.
var AllStates = []string{StateQueued, StateRunning, StatePassed, StateFailed, StateCancelled, StateWithdrawn, StateLost, StateError}

// JobStats is what jobs.stats returns: the queue now and what finished in a recent window.
type JobStats struct {
	Counts   map[string]int `json:"counts"`   // every job by state, all time (queued and running are the queue now)
	Since    time.Time      `json:"since"`    // start of the window
	Finished map[string]int `json:"finished"` // jobs that finished in the window, by state
	Hourly   []HourStat     `json:"hourly"`   // the window in hours, oldest first
}

// HourStat counts the jobs that finished in one hour.
type HourStat struct {
	Hour   time.Time `json:"hour"`
	Passed int       `json:"passed"`
	Failed int       `json:"failed"`
	Other  int       `json:"other"` // cancelled, withdrawn, lost, error
}
