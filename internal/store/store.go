// Package store defines the Store the server runs on, plus the storage-independent rules every
// implementation shares (spec validation, job resolution, diffs, settings defaults). The SQLite
// implementation lives in store/sqlite; store/storetest is the conformance suite any
// implementation must pass.
//
// Every method is scoped to an org. Errors are *api.Error values with stable codes.
package store

import (
	"context"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Principal is the caller behind a token.
type Principal struct {
	Org     string
	Name    string // token name; the actor in events
	Scopes  []string
	Machine string // set for machine tokens
}

// MachineTokenPrefix names a machine's token ("machine:<name>"). Token names created through the
// API cannot contain ':' so they never collide.
const MachineTokenPrefix = "machine:"

// Submission is a jobs.submit call as the store sees it.
type Submission struct {
	Request api.SubmitRequest
	Actor   string // token name; owner of the job and the scope of request_id idempotency
	// Waiting names the machines with an open lease poll right now; only used for if_idle.
	Waiting []string
}

// Store is the persistent state of one server.
type Store interface {
	// Tokens. Only hashes are stored; the caller generates secrets.
	Authenticate(ctx context.Context, org, hash string) (Principal, error)
	CreateToken(ctx context.Context, org, name string, scopes []string, hash, actor string) (api.Token, error)
	ListTokens(ctx context.Context, org string) ([]api.Token, error)
	RevokeToken(ctx context.Context, org, name, actor string) error
	HasScope(ctx context.Context, org, scope string) (bool, error)

	// Projects and settings.
	ApplyProject(ctx context.Context, org string, spec api.ProjectSpec, dryRun bool, actor string) (api.ApplyResult, error)
	RollbackProject(ctx context.Context, org, name string, version int, actor string) (api.ApplyResult, error)
	Project(ctx context.Context, org, name string) (api.Project, error)
	Projects(ctx context.Context, org string) ([]api.Project, error)
	ProjectHistory(ctx context.Context, org, name string) ([]api.Project, error)
	Settings(ctx context.Context, org string) (api.Settings, error)
	PutSettings(ctx context.Context, org string, s api.Settings, actor string) (api.Settings, error)

	// Jobs. The caller checks that the commit is in the mirror before Submit.
	Submit(ctx context.Context, org string, sub Submission) (api.SubmitResult, error)
	Job(ctx context.Context, org, id string) (api.Job, error)
	Jobs(ctx context.Context, org string, f api.JobFilter) ([]api.Job, error)
	// Cancel ends a queued job or asks a running one to stop. ownerOnly restricts it to the
	// actor's own jobs (submit scope).
	Cancel(ctx context.Context, org, id, reason, actor string, ownerOnly bool) (api.CancelResult, error)
	CancelMatching(ctx context.Context, org string, f api.JobFilter, reason, actor string) (api.CancelResult, error)
	Withdraw(ctx context.Context, org, id, actor string) (api.Job, error)
	Prioritize(ctx context.Context, org, id, actor string) (api.Job, error)
	Outputs(ctx context.Context, org, id string) (map[string][]byte, error)
	// ReadLog returns up to max bytes of the job log from offset, the job, and the log size.
	ReadLog(ctx context.Context, org, id string, offset, max int64) ([]byte, api.Job, int64, error)

	// Machine protocol. Claim asks the scheduler for a job for machine; waiting names the
	// machines with an open lease poll (the scheduler may hold a job back for one of them).
	Claim(ctx context.Context, org, machine string, waiting []string) (Claimed, error)
	// AppendLog stores attempt log bytes at offset and extends the lease. On a conflict the reply
	// still carries the accepted count.
	AppendLog(ctx context.Context, org, machine, id, lease string, offset int64, data []byte) (api.LogReply, error)
	Report(ctx context.Context, org, machine, id, lease string, r api.Report) error
	// LeasedJob returns the job if lease is its current lease on machine (stale_lease otherwise).
	LeasedJob(ctx context.Context, org, machine, id, lease string) (api.Job, error)
	// Reap requeues, loses or cancels running jobs whose lease expired. Returns how many changed.
	Reap(ctx context.Context, org string) (int, error)
	// Preempt asks machines to stop the preemptible jobs the scheduler picks as victims for
	// higher-priority jobs that have waited preempt_after. Returns how many it asked to stop.
	Preempt(ctx context.Context, org string) (int, error)
	// Profiles lists the learned usage per project scope (all projects for "").
	Profiles(ctx context.Context, org, project string) ([]api.Profile, error)

	// Machines.
	CreateInvite(ctx context.Context, org, hash string, expires time.Time, labels []string, actor string) error
	Join(ctx context.Context, org, codeHash string, req api.JoinRequest, tokenHash string) (api.Machine, error)
	Machines(ctx context.Context, org string) ([]api.Machine, error)
	// TouchMachine records a lease poll: last seen, the memory in use, and budget/labels/version
	// when given.
	TouchMachine(ctx context.Context, org, name string, t Touch) error
	SetMachineState(ctx context.Context, org, name, state, actor string) (api.Machine, error)
	RemoveMachine(ctx context.Context, org, name, actor string) error

	// Retention. Purge deletes jobs that ended before `before` (row, outputs, log, request ids)
	// and returns how many. Commits returns, per project, the commits of every job still stored
	// (active or retained), which the git mirrors must keep.
	Purge(ctx context.Context, org string, before time.Time) (int, error)
	Commits(ctx context.Context, org string) (map[string]map[string]bool, error)

	// Events and usage.
	Events(ctx context.Context, org string, since int64, types []string, limit int) ([]api.Event, error)
	Usage(ctx context.Context, org string, from, until time.Time) (api.Usage, error)

	// Changes returns a channel closed at the next state change (job, machine, event, log bytes).
	// Take it before reading state so a change in between is not missed.
	Changes() <-chan struct{}
	// Generation counts committed changes that can alter a scheduling decision (jobs,
	// machines, settings, measured usage; not log bytes). A lease poll woken by a change claims
	// again only if it moved, so log traffic does not rerun the scheduler.
	Generation() uint64
	// Ping checks the store accepts writes.
	Ping(ctx context.Context) error
	Close() error
}

// Claimed is the answer to a claim. Lease is nil when the machine gets nothing; Recheck is when
// to ask again even if nothing changes (a hold expires), zero when only a change can help.
type Claimed struct {
	Lease   *api.Lease
	Recheck time.Time
}

// Touch is what a lease poll tells about the machine. Zero fields are left unchanged.
// JobMemory is recorded on the machine's running jobs it names.
type Touch struct {
	Budget    api.Budget
	Labels    []string
	Version   string
	JobMemory map[string]int64
}

// waitingKey carries the machines with an open lease poll to Job and Jobs.
type waitingKey struct{}

// WithWaiting attaches the machines with an open lease poll, so a store explaining queued jobs
// (Job, Jobs) knows which machines a job may be held for.
func WithWaiting(ctx context.Context, machines []string) context.Context {
	return context.WithValue(ctx, waitingKey{}, machines)
}

// Waiting returns the machines WithWaiting attached.
func Waiting(ctx context.Context) []string {
	w, _ := ctx.Value(waitingKey{}).([]string)
	return w
}

// OnlineWindow is how recently a machine must have called in to count as online.
const OnlineWindow = 2 * time.Minute
