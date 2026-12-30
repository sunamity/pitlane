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
	"github.com/sunamity/pitlane/internal/savings"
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
	// Images keys the builds the project declares (Resolve); the server fills it.
	Images ImageInputs
	Tree   string
	// Snapshot is whether the job may write the project's snapshot cache (SnapshotAccess),
	// decided by the server from the commit, the submission's env and the token.
	Snapshot SnapshotGrant
	// Pin runs the job on the machine of that name only, which must be a pinned one
	// (sched.Machine.Pinned): api.Job.Pin. Only the server sets it.
	Pin string
}

// WaitingFunc names the machines of an org with an open lease poll right now. A store is given
// one when it is opened: the scheduler may hold a job back for a waiting machine, and if_idle
// submissions need one.
type WaitingFunc func(org string) []string

// UpgradeComingFunc reports whether a machine of an org that runs version will be upgraded to
// the server's release: the release is known, newer than version and runnable by the server, and
// the machine's upgrade to it has not failed. agent_upgrades is the store's own (settings). A
// store asks it for every decision about a job held from the machine (ReleaseHold), so it must
// not call the store.
type UpgradeComingFunc func(org, machine, version string) bool

// ReleaseHold is a machine a job waits to upgrade: its release may not build the job's image
// (api.YieldRelease). The scheduler does not offer the job to that machine while it still runs
// Version, an upgrade of it is coming and the hold is younger than ReleaseHoldMax.
type ReleaseHold struct {
	Version string `json:"version"`
	Since   int64  `json:"since"` // ms
}

// ReleaseHoldMax bounds a release hold: past it the job may go to the machine again (and ends
// as an infrastructure error there if its release still may not build the image).
const ReleaseHoldMax = 3 * api.UpgradeRetry

// Store is the persistent state of one server.
type Store interface {
	// Tokens. Only hashes are stored; the caller generates secrets.
	Authenticate(ctx context.Context, org, hash string) (Principal, error)
	CreateToken(ctx context.Context, org, name string, scopes []string, hash, actor string) (api.Token, error)
	ListTokens(ctx context.Context, org string) ([]api.Token, error)
	RevokeToken(ctx context.Context, org, name, actor string) error
	HasScope(ctx context.Context, org, scope string) (bool, error)

	// Devices (api.Device): paired phones, each with a token of its own (api.DeviceTokenPrefix +
	// id). StartDevicePairing stores a one-time code (its hash), dropping expired ones; at most
	// MaxDevicePairings wait per person. PairDevice uses the code (not_found when unknown, used
	// or expired) and makes the device and its token in one transaction. RevokeDevice deletes the
	// device, its token and the token's sessions (tokens.revoke of the token does too; of a
	// person's token, their devices and waiting codes go with it).
	StartDevicePairing(ctx context.Context, org string, p DevicePairing) error
	PairDevice(ctx context.Context, org, codeHash string, d api.Device, tokenHash string) (api.Device, error)
	Devices(ctx context.Context, org string) ([]api.Device, error)
	DeviceByToken(ctx context.Context, org, tokenName string) (api.Device, error)
	UpdateDevice(ctx context.Context, org, id string, ch DeviceChange) (api.Device, error)
	RevokeDevice(ctx context.Context, org, id, actor string) error

	// Projects and settings.
	ApplyProject(ctx context.Context, org string, spec api.ProjectSpec, dryRun bool, actor string) (api.ApplyResult, error)
	RollbackProject(ctx context.Context, org, name string, version int, actor string) (api.ApplyResult, error)
	Project(ctx context.Context, org, name string) (api.Project, error)
	Projects(ctx context.Context, org string) ([]api.Project, error)
	ProjectHistory(ctx context.Context, org, name string) ([]api.Project, error)
	Settings(ctx context.Context, org string) (api.Settings, error)
	PutSettings(ctx context.Context, org string, s api.Settings, actor string) (api.Settings, error)

	// Jobs. The caller checks that the commit is in the mirror before Submit. Job and Jobs are
	// plain reads; Annotate adds the scheduler's view for display.
	Submit(ctx context.Context, org string, sub Submission) (api.SubmitResult, error)
	Job(ctx context.Context, org, id string) (api.Job, error)
	// JobState is a job's state alone, for long polls.
	JobState(ctx context.Context, org, id string) (string, error)
	Jobs(ctx context.Context, org string, f api.JobFilter) ([]api.Job, error)
	// Annotate adds the scheduler's view to jobs read with Job or Jobs: each one's learned
	// estimate, and for queued jobs their scheduling cost, why they wait and when they are
	// predicted to start.
	Annotate(ctx context.Context, org string, jobs []api.Job) error
	// Sharded runs. Submit of a scope with shards returns a group (SubmitResult.Group): one job
	// per shard, each scheduled on its own. A group's state derives from the latest job of each
	// shard; a failed shard cancels the shards still queued. Group is not_found for an unknown
	// id; GroupState is the state alone, for long polls; Groups lists newest first (f.States
	// match the derived state).
	Group(ctx context.Context, org, id string) (api.Group, error)
	GroupState(ctx context.Context, org, id string) (string, error)
	Groups(ctx context.Context, org string, f api.JobFilter) ([]api.Group, error)
	// CancelGroup cancels every queued or running shard; ownerOnly as for Cancel.
	CancelGroup(ctx context.Context, org, id, reason, actor string, ownerOnly bool) (api.CancelResult, error)
	// RetryGroup queues a new job for shard (0: every finished shard that did not pass),
	// keeping the other shards' results.
	RetryGroup(ctx context.Context, org, id string, shard int, actor string) (api.Group, error)
	// RetryJob queues a copy of a finished job in no group, linked to it (api.Job.RetryOf);
	// conflict for a shard, an unfinished job or one the server pinned.
	RetryJob(ctx context.Context, org, id, actor string) (api.Job, error)
	// Cancel ends a queued job or asks a running one to stop. ownerOnly restricts it to the
	// actor's own jobs (submit scope).
	Cancel(ctx context.Context, org, id, reason, actor string, ownerOnly bool) (api.CancelResult, error)
	CancelMatching(ctx context.Context, org string, f api.JobFilter, reason, actor string) (api.CancelResult, error)
	// JobStats counts jobs per state (every state present, zero included) and the jobs that
	// finished since `since`, per state and per hour. f.States and f.Limit are ignored.
	JobStats(ctx context.Context, org string, f api.JobFilter, since time.Time) (api.JobStats, error)
	// Agents groups the jobs created or finished since, and the active ones, by agent session.
	Agents(ctx context.Context, org string, since time.Time) ([]api.AgentSession, error)
	Withdraw(ctx context.Context, org, id, actor string) (api.Job, error)
	Prioritize(ctx context.Context, org, id, actor string) (api.Job, error)
	Outputs(ctx context.Context, org, id string) (map[string][]byte, error)
	// MoveOutputs moves the outputs that releases up to v0.12 kept in the job's row to where they
	// are now, newest job first, at most one job per call. before is where to go on (0: from the
	// newest job); next is the before of the next call, 0 when none is left. After an error too:
	// next is then past a job that could not be moved, which the error names. Outputs finds a
	// job's either way, so it may stop anywhere and start over.
	MoveOutputs(ctx context.Context, before int64) (next int64, moved bool, err error)
	// ReadLog returns up to max bytes of the job log from offset, the job, and the log size.
	ReadLog(ctx context.Context, org, id string, offset, max int64) ([]byte, api.Job, int64, error)

	// Machine protocol. Claim asks the scheduler for a job for machine.
	// Claim leases machine a job. token (a hash; "" skips the check) must still be machine's:
	// a poll whose machine was removed, or joined anew under its name, gets nothing.
	Claim(ctx context.Context, org, machine, token string) (Claimed, error)
	// AppendLog stores attempt log bytes at offset and extends the lease: the job's heartbeat.
	// mem is the memory the job's containers use now (0: not measured), phase what the attempt
	// does now (api.Phase*; "": not reported; a change emits job.phase). The reply says whether
	// to stop the job. On a conflict the reply still carries the accepted count.
	AppendLog(ctx context.Context, org, machine, id, lease string, offset int64, data []byte, mem int64, phase string) (api.LogReply, error)
	Report(ctx context.Context, org, machine, id, lease string, r api.Report) error
	// LeasedJob returns the job if lease is its current lease on machine (stale_lease otherwise).
	LeasedJob(ctx context.Context, org, machine, id, lease string) (api.Job, error)
	// Reap requeues, loses or cancels running jobs whose lease expired. When the server itself
	// stalled (it could not take heartbeats: a long wait for the database, or a late pass), it
	// expires none and gives every running lease a fresh TTL instead: a machine is not blamed for
	// heartbeats the server could not take.
	Reap(ctx context.Context, org string) (Reaped, error)
	// Preempt asks machines to stop the preemptible jobs the scheduler picks as victims for
	// higher-priority jobs that have waited preempt_after. Returns how many it asked to stop. It
	// runs every second and returns at once when nothing it decides on changed.
	Preempt(ctx context.Context, org string) (int, error)
	// Profiles lists the learned usage per project scope (all projects for "").
	Profiles(ctx context.Context, org, project string) ([]api.Profile, error)

	// Images built from project repositories (architecture §4, Images). Submit records the keys
	// a job needs (state missing). One job at a time holds the build lease of a key on a
	// platform, for as long as it holds its own job lease (lease): it ends with the job, a
	// requeue or missed heartbeats. Image is one row (code not_found when no job asked for it).
	Image(ctx context.Context, org, key, platform string) (api.Image, error)
	// LeaseImage grants machine's job the build lease, or answers code image_building (another
	// machine holds it) or conflict (already built).
	LeaseImage(ctx context.Context, org, key, platform, machine, job, lease string) error
	// ReleaseImage gives up the lease machine's job holds, if it holds it.
	ReleaseImage(ctx context.Context, org, key, platform, machine, job string) error
	// ImageBuilt records the upload of the lease holder (conflict when it no longer holds the
	// lease) and emits image.built.
	ImageBuilt(ctx context.Context, org, key, platform, machine, job string, up Upload) (api.Image, error)
	// ImageLoaded records that machine's job downloaded the image and emits image.loaded.
	ImageLoaded(ctx context.Context, org, key, platform, machine, job string) error
	// Images lists the images of a project (all for ""), by project and most recently used first.
	Images(ctx context.Context, org, project string) ([]api.Image, error)
	// DeleteImages marks the built images of key (one platform, or all for "") missing again and
	// returns them as they were, so the caller deletes their files.
	DeleteImages(ctx context.Context, org, key, platform, actor string) ([]api.Image, error)
	// RetainImages removes the images of each key last used before `before`, except the keep
	// most recently used keys of each project and keys being built, and returns them.
	RetainImages(ctx context.Context, org string, before time.Time, keep int) ([]api.Image, error)
	// EvictImages marks stored images missing, least recently used first, until the built ones
	// take at most maxTotal bytes, sparing images unfinished jobs need and keepKey/keepPlatform;
	// it returns them as they were.
	EvictImages(ctx context.Context, org string, maxTotal int64, keepKey, keepPlatform string) ([]api.Image, error)

	// Machines.
	CreateInvite(ctx context.Context, org, hash string, expires time.Time, labels []string, actor string) error
	// CreateWorkerInvite is an invite for the cloud worker worker: the machine that joins with
	// it carries Machine.CloudWorker. It emits no machine.invited (cloud.worker_started tells).
	CreateWorkerInvite(ctx context.Context, org, hash string, expires time.Time, worker string) error
	Join(ctx context.Context, org, codeHash string, req api.JoinRequest, tokenHash string) (api.Machine, error)
	// TailnetKey counts a Tailscale auth key for an unused, unexpired invite and emits
	// machine.tailnet_key; at most max per invite (busy past it), invite_invalid for an unknown,
	// used or expired code. The code is not used up.
	TailnetKey(ctx context.Context, org, codeHash string, max int) error
	// UntailnetKey gives back a count TailnetKey took, when no key came of it.
	UntailnetKey(ctx context.Context, org, codeHash string) error
	Machines(ctx context.Context, org string) ([]api.Machine, error)
	// TouchMachine records a lease poll: last seen, and budget/labels/version when given. The
	// budget is the machine's own (MachineBudget); a budget set on the server stays in force.
	TouchMachine(ctx context.Context, org, name string, t Touch) error
	// SetHostStats keeps a machine's latest host sample (machine.stats), in memory only: it
	// stamps SampledAt with the store's clock, Machines shows it (Stale once older than
	// api.HostStatsStale), and with respect_host_memory the scheduler keeps jobs off a host
	// without the memory for them. A sample that leaves more room is a scheduling change.
	SetHostStats(ctx context.Context, org, name string, h api.HostStats) error
	SetMachineState(ctx context.Context, org, name, state, actor string) (api.Machine, error)
	// SetMachineBudget updates a machine's CPU/memory pair and/or job limit, which wins over the
	// one it reports until cleared with nil, and emits machine.budget.
	// Nil also clears the machine's class limits.
	SetMachineBudget(ctx context.Context, org, name string, b *api.BudgetUpdate, actor string) (api.Machine, error)
	// SetMachineLimits sets a machine's own class limits (api.BudgetRequest.Limits: a negative
	// count removes one), which stand in for the settings limits on it, and emits machine.budget.
	SetMachineLimits(ctx context.Context, org, name string, limits map[string]int, actor string) (api.Machine, error)
	// BudgetOverride is the budget set on the server for a machine, nil when none (machine.stats).
	BudgetOverride(ctx context.Context, org, name string) (*api.Budget, error)
	RemoveMachine(ctx context.Context, org, name, actor string) error

	// Join requests (approve-on-join). RequestJoin records a request from a machine without a
	// code (CheckJoinAsk): source is the address it came from, secretHash the hash of the secret
	// it polls with. It refuses when settings join_requests is off and answers busy past the
	// limits below; a refused request writes nothing. It purges expired requests. CollectJoin answers the machine's poll: the first poll after an approval creates
	// the machine with the token hash the request carried, as Join does, and later polls answer
	// joined again while that token exists. ApproveJoin takes the verification code only;
	// ref (reject) is a request id or its verification code, in any case.
	RequestJoin(ctx context.Context, org string, req api.JoinAsk, source, secretHash string) (api.MachineRequest, error)
	CollectJoin(ctx context.Context, org, id, secretHash string) (api.JoinRequestStatus, error)
	JoinRequests(ctx context.Context, org string) ([]api.MachineRequest, error) // pending ones, oldest first, codes masked (api.MaskVerify)
	ApproveJoin(ctx context.Context, org, code string, o api.ApproveRequest, actor string) (api.MachineRequest, error)
	RejectJoin(ctx context.Context, org, ref, actor string) (api.MachineRequest, error)
	// RejectJoinSource rejects every undecided request from source and returns them.
	RejectJoinSource(ctx context.Context, org, source, actor string) ([]api.MachineRequest, error)

	// Retention. Purge deletes jobs that ended before `before` (row, outputs, log, request ids)
	// and returns how many. Commits returns, per project, the commits of every job still stored
	// (active or retained), which the git mirrors must keep.
	Purge(ctx context.Context, org string, before time.Time) (int, error)
	Commits(ctx context.Context, org string) (map[string]map[string]bool, error)
	// PurgeOutputs deletes the outputs of jobs that ended before `before`, and keeps the jobs;
	// those of a job that later ones may be cached from only when it ended before cachedBefore, and
	// not while a cache hit that ended since `before` shows them as its own. It returns how many
	// jobs it did. A job whose outputs were purged answers no later job.
	PurgeOutputs(ctx context.Context, org string, before, cachedBefore time.Time) (int, error)

	// Work: what the VCS sync last read of a project's repository (architecture, "Work and
	// VCS"), keyed by project and repo. PutWork upserts pull requests and replaces the release
	// state, and when that changed anything emits work.updated, which wakes event streams but
	// never lease polls. Work joins the stored pull requests of the project's vcs.repo with its
	// jobs of the last WorkWindow and its active jobs (BuildWork). PurgeWork deletes pull
	// requests closed before closedBefore, and rows not synced since staleBefore.
	PutWork(ctx context.Context, org, project, repo string, u WorkUpdate) error
	PullRequests(ctx context.Context, org, project, repo string) ([]api.PullRequest, error)
	ReleaseState(ctx context.Context, org, project, repo string) (api.ReleaseState, error)
	Work(ctx context.Context, org string, p api.Project) ([]api.WorkStage, error)
	PurgeWork(ctx context.Context, org string, closedBefore, staleBefore time.Time) (int, error)

	// Approvals (architecture, "Approvals"): per subject (a pull request or a branch of a
	// project), rounds of attachments, a request and a decision. Writes record approval.* and
	// attachment.* events, which wake event streams and long polls but never lease polls.
	//
	// Attach stores an attachment's row in the subject's current round (opening the next round
	// after a decision; creating the subject as a draft), refusing past the limits (code
	// too_large). Every attachment is kept: nothing replaces an earlier one.
	// A change to the current round's attachments counts in its evidence (Approval.Evidence),
	// so a decision naming what was shown before is refused. only, when set, is a caller below the project's
	// vcs.expose: it may not write to a subject another name takes part in (forbidden), checked in
	// the transaction.
	Attach(ctx context.Context, org string, a api.Attachment, lim AttachLimits, only string) (api.Attachment, error)
	// RequestApproval makes or replaces the pending request of a subject.
	RequestApproval(ctx context.Context, org string, in ApprovalInput) (api.Approval, error)
	// WithdrawApproval returns the current request to draft for its requester or an admin.
	WithdrawApproval(ctx context.Context, org, project, subject string, req api.WithdrawRequest, actor string, admin bool) (api.Approval, error)
	// DecideApproval decides the pending request: conflict when nothing is pending, or when
	// d.Request, d.Evidence or d.HeadSHA name another request, evidence or head than now; forbidden when actor
	// requested or attached to the round. The decision records the request's commit. Its marks
	// (store.CheckMarks) must name image files of the round (bad_request otherwise); d.Marked are
	// the screenshots the caller drew them on, whose files the decision then names: those that
	// fit under the caps (lim) with the stored attachments, the others not (the caller removes
	// the files the decision does not name).
	DecideApproval(ctx context.Context, org, project, subject string, d api.DecideRequest, lim AttachLimits, actor string) (api.Approval, error)
	// CheckDecide runs DecideApproval's checks and records nothing: callers check a decision
	// before drawing its marks.
	CheckDecide(ctx context.Context, org, project, subject string, d api.DecideRequest, actor string) error
	// Approval is one subject's approval with its history and earlier rounds' attachments
	// (not_found when there is none).
	Approval(ctx context.Context, org, project, subject string) (api.Approval, error)
	// ApprovalState is an approval's state, round, request and evidence alone, for long polls.
	ApprovalState(ctx context.Context, org, project, subject string) (ApprovalPosition, error)
	// Approvals lists approvals, most recently updated first, without history.
	Approvals(ctx context.Context, org string, f ApprovalFilter) ([]api.Approval, error)
	// Participants are the names that requested or attached to a subject (who may read it
	// below vcs.expose).
	Participants(ctx context.Context, org, project, subject string) ([]string, error)
	AttachmentByID(ctx context.Context, org, id string) (api.Attachment, error)
	// DeleteAttachment deletes an attachment's row and returns it, recording who deleted it.
	// With openOnly it deletes only from a round not yet decided (conflict otherwise), checked in
	// the transaction; an issue's attachment has no rounds to decide.
	DeleteAttachment(ctx context.Context, org, id, actor string, openOnly bool) (api.Attachment, error)
	// MarkedImages are the marked copies of a screenshot attachment (api.MarkedImage, one per
	// decision that marked it). DeleteAttachment deletes them with the attachment.
	MarkedImages(ctx context.Context, org, attachment string) ([]api.MarkedImage, error)
	// PurgeApprovals deletes approvals decided before `before`, or whose pull request closed or
	// merged before it, with their history, attachments and marked screenshots; it returns the
	// stored files it deleted (marked screenshots as attachments of their project), whose files
	// the caller removes, and how many approvals went.
	PurgeApprovals(ctx context.Context, org string, before time.Time) ([]api.Attachment, int, error)
	// AttachmentFiles lists every stored attachment's and marked screenshot's project and file,
	// for sweeping files no row names.
	AttachmentFiles(ctx context.Context, org string) (map[string]map[string]bool, error)

	// Issues (architecture, "Issues"): per project, numbered from 1 and never reused, each with
	// an activity stream, links and attachments (in the approvals' attachment store, subject
	// issue:<number>). A project's first issue claims its issue key (ProjectSpec.IssueKey) for
	// good: ApplyProject then refuses changing it (conflict), and refuses another project's
	// issues.key naming it. Writes record issue.* (attachments: attachment.*) events, which wake
	// event streams but never lease polls.
	//
	// CreateIssue files an issue (CheckIssueInput); code invalid_spec when the project has no
	// key, conflict when another project claimed it.
	CreateIssue(ctx context.Context, org string, in IssueInput) (api.Issue, error)
	// UpdateIssue applies a change, one activity entry per field that changed, and returns the
	// issue; conflict when ch.Revision names an older revision.
	UpdateIssue(ctx context.Context, org, project string, number int, ch IssueChange, actor string) (api.Issue, error)
	CommentIssue(ctx context.Context, org, project string, number int, body, actor string) (api.IssueActivity, error)
	// LinkIssue adds a link (NormalizeLink; a job must be the project's) and returns it, or the
	// one that exists. UnlinkIssue removes one (not_found when there is none).
	LinkIssue(ctx context.Context, org, project string, number int, l api.IssueLink) (api.IssueLink, error)
	UnlinkIssue(ctx context.Context, org, project string, number int, kind, ref, actor string) error
	// BlockIssue records that an issue is blocked by another of the same project (bad_request
	// across projects or for itself; conflict when it would close a loop, or past
	// api.IssueBlockersMax) and returns the blocked issue; one that exists is kept. UnblockIssue
	// removes one (not_found when there is none). Both record activity on both issues and
	// issue.linked events; an issue.ready event goes for a todo issue whose last open blocker
	// closed or was removed, once per transaction.
	BlockIssue(ctx context.Context, org, project string, number int, blockerProject string, blockerNumber int, actor string) (api.Issue, error)
	UnblockIssue(ctx context.Context, org, project string, number int, blockerProject string, blockerNumber int, actor string) (api.Issue, error)
	// AttachIssue stores an attachment's row on an issue's body (Round 0) or one of its comments
	// (Round: the comment's seq), within the limits Attach applies.
	AttachIssue(ctx context.Context, org string, a api.Attachment, lim AttachLimits) (api.Attachment, error)
	// ImportIssue upserts an issue by its external id (CheckImport).
	ImportIssue(ctx context.Context, org, project string, in api.IssueImport, actor string) (api.IssueImportResult, error)
	// Issue is one issue with a page of its activity, its links and attachments (not_found when
	// none).
	Issue(ctx context.Context, org, project string, number int, page ActivityPage) (api.Issue, error)
	// IssueProject is the project that claimed an issue key (not_found when none did).
	IssueProject(ctx context.Context, org, key string) (string, error)
	// Issues is a page of issues (IssueFilter) with their links, without body, activity or
	// attachments, and the cursor of the next page.
	Issues(ctx context.Context, org string, f IssueFilter) (api.IssueList, error)
	// IssueFacets counts the labels and assignees of the projects' issues in the statuses.
	IssueFacets(ctx context.Context, org string, projects, statuses []string) (api.IssueFacets, error)

	// Events and usage. Events returns events after since, oldest first; LatestEvents returns the
	// newest limit events after since, newest first.
	Events(ctx context.Context, org string, q EventQuery) ([]api.Event, error)
	LatestEvents(ctx context.Context, org string, q EventQuery) ([]api.Event, error)
	Usage(ctx context.Context, org string, from, until time.Time) (api.Usage, error)
	// Runs totals the counted runs that ended in [from, until) by day, machine and declared size,
	// purged jobs included (zero from: the whole history).
	Runs(ctx context.Context, org string, from, until time.Time) ([]savings.Run, error)
	// FirstRun is the start of the UTC day of the first counted run, zero when there is none.
	FirstRun(ctx context.Context, org string) (time.Time, error)
	// SavingsConfig is the stored config as put, zero when none was; PutSavingsConfig stores a
	// normalized one.
	SavingsConfig(ctx context.Context, org string) (api.SavingsConfig, error)
	PutSavingsConfig(ctx context.Context, org string, c api.SavingsConfig, actor string) error

	// Cloud overflow. CloudConfig is the config as put (credentials as the server sealed them),
	// zero when none was. PutCloudConfig stores c after check (if any) passed, in the same
	// transaction, given the config before and the workers not gone. CloudWorkers lists the
	// org's worker records, newest first. PruneCloudWorkers deletes gone ones that went before
	// before.
	//
	// A worker record moves creating → starting → joined → draining → gone, only forward, and
	// gone is final. CreateCloudWorker writes a new record after admit (if any) passed, in the
	// same transaction, given the config and the workers not gone: the caps are checked against
	// what is there now. Every later change is one CloudWorkerStep, which reads the record, its
	// machine and the machine's jobs afresh in its transaction and refuses a step that no longer
	// fits (conflict). The record is returned as it is after the step, or as it is on refusal.
	CloudConfig(ctx context.Context, org string) (api.CloudConfig, error)
	// PutCloudConfig writes c, or what prepare (if any) makes of it given the stored config and
	// the workers not gone, in the same transaction; prepare's error refuses the write.
	PutCloudConfig(ctx context.Context, org string, c api.CloudConfig, actor string, prepare func(old api.CloudConfig, live []api.CloudWorker) (api.CloudConfig, error)) (api.CloudConfig, error)
	CloudWorkers(ctx context.Context, org string) ([]api.CloudWorker, error)
	CreateCloudWorker(ctx context.Context, org string, w api.CloudWorker, admit func(c api.CloudConfig, live []api.CloudWorker) error) error
	CloudWorkerStep(ctx context.Context, org, name string, st WorkerStep) (api.CloudWorker, error)
	PruneCloudWorkers(ctx context.Context, org string, before time.Time) error
	// CloudEvent records an event of the cloud control loop (e.g. cloud.baked).
	CloudEvent(ctx context.Context, ev api.Event) error

	// Web UI sessions. Only hashes of session ids are stored. A session is bound to the hash of
	// the token it was opened with: revoking the token deletes its sessions. Session reads and
	// writes are not state changes (they do not wake Changes waiters).
	CreateSession(ctx context.Context, org string, sess Session) error
	// Session returns the session with this id hash (code unauthorized if there is none).
	Session(ctx context.Context, org, idHash string) (Session, error)
	ExtendSession(ctx context.Context, org, idHash string, expires time.Time) error
	DeleteSession(ctx context.Context, org, idHash string) error
	// DeleteExpiredSessions removes sessions that expired before now.
	DeleteExpiredSessions(ctx context.Context, org string, now time.Time) error

	// Changes returns a channel closed at the next state change (job, machine, event, log bytes).
	// Take it before reading state so a change in between is not missed.
	Changes() <-chan struct{}
	// SchedChanges returns a channel closed at the next change a scheduling decision depends on
	// (jobs, machines, settings, learned costs, a job's memory outgrowing its schedule; not log
	// bytes or heartbeats). Lease polls wait on it.
	SchedChanges() <-chan struct{}
	// Ping checks the store accepts writes.
	Ping(ctx context.Context) error
	Close() error
}

// Claimed is the answer to a claim. Lease is nil when the machine gets nothing; Recheck is when
// to ask again even if nothing changes (a threshold of the scheduler's rules is crossed, see
// sched.State.NextChange), zero when only a change can help.
type Claimed struct {
	Lease   *api.Lease
	Recheck time.Time
}

// Upload is a stored image upload: its size, sha256, image IDs (imagetar.Info.IDs) and the
// file it is stored in (unique per upload, so a late upload never replaces a newer one).
type Upload struct {
	Size     int64
	SHA256   string
	ImageIDs []string
	File     string
}

// AttachLimits bound stored attachments: the bytes of one project's and of all (0: no cap).
type AttachLimits struct {
	Project, Total int64
}

// ApprovalInput is an approvals.request as the store sees it. Agent comes from the request's
// agent labels.
type ApprovalInput struct {
	Project, Subject string
	Summary, Title   string
	HeadSHA          string
	Agent            *api.WorkAgent
	Actor            string
	Source           string // "" or "label"
	// Only, when set, is a caller below the project's vcs.expose (see Attach).
	Only string
}

// ApprovalPosition is where an approval is: its state, round and request entry.
type ApprovalPosition struct {
	State                    string
	Round, Request, Evidence int
}

// ApprovalFilter selects approvals: of a project ("" all), in states (none: all), one subject
// ("" all), at most Limit (default and maximum 500). With Participant, only those of the Visible
// projects and the subjects Participant requested or attached to (names compare without case).
type ApprovalFilter struct {
	Project     string
	States      []string
	StaleOnly   bool // pending alone: select stale requests instead of current ones
	Subject     string
	Before      string // an approval's id: only the ones listed after it
	Limit       int
	Participant string
	Visible     []string
}

// Touch is what a lease poll tells about the machine. Zero fields are left unchanged.
type Touch struct {
	Budget  api.BudgetUpdate
	Labels  []string
	Version string
	// ServerBudget: the agent applies a budget set on the server (LeaseRequest.ServerBudget).
	// Always stored, as the latest poll says.
	ServerBudget bool
}

// EventQuery selects events: after Since, of the given types (all when empty), about one job
// (all when empty), at most Limit (default and maximum 1000).
type EventQuery struct {
	Since  int64
	Before int64 // events with a lower seq than this; 0 for all
	Types  []string
	Job    string
	Limit  int
}

// DevicePairing is a pairing code waiting to be used (store.StartDevicePairing).
type DevicePairing struct {
	CodeHash  string
	Person    string
	Scopes    []string // the device token's
	CreatedAt time.Time
	ExpiresAt time.Time
}

// MaxDevicePairings is how many unused, unexpired pairing codes a person may hold at once.
const MaxDevicePairings = 5

// DeviceChange is what UpdateDevice sets: Seen always; the push registration when PushToken is
// set (an empty one removes it); Notify when set.
type DeviceChange struct {
	Seen      time.Time
	PushToken *string
	PushEnv   string
	Notify    *api.DeviceNotify
}

// Session is a web UI login.
type Session struct {
	IDHash    string
	TokenHash string
	// Origin is what the session was opened with: SessionFromToken (a token login) or
	// SessionFromAccess (a person's verified proxy identity). Only the latter may call people
	// operations where a proxy login is configured.
	Origin    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Session origins.
const (
	SessionFromToken  = "token"
	SessionFromAccess = "access"
)

// Join request limits: requests expire (and are then purged) after JoinRequestTTL; at most
// MaxPendingJoinRequests wait at once, MaxPendingJoinRequestsPerSource of them from one source
// address, and one address makes at most MaxJoinRequestsPerSource per JoinRequestWindow. A
// request carries at most MaxJoinAskLabels labels.
const (
	JoinRequestTTL                  = 24 * time.Hour
	MaxPendingJoinRequests          = 20
	MaxPendingJoinRequestsPerSource = 2
	MaxJoinRequestsPerSource        = 5
	JoinRequestWindow               = time.Hour
	MaxJoinAskLabels                = 32
)

// OnlineWindow is how recently a machine must have called in to count as online.
const OnlineWindow = 2 * time.Minute

// StepKind is what a WorkerStep does to a cloud worker record.
type StepKind int

const (
	// StepNote changes bookkeeping only (WorkerStep.Note: idle since, first lease, end time,
	// reason); state and VM id stay. Not on a gone record.
	StepNote StepKind = iota
	// StepStarted records the provider's VM id (WorkerStep.ID) on a record without one; a
	// creating record becomes starting, any other keeps its state. A gone record refuses it: the
	// VM needs a record of its own.
	StepStarted
	// StepJoined moves starting to joined (Join does it itself; this is for older records).
	StepJoined
	// StepDrain moves creating, starting or joined to draining with WorkerStep.Reason, and drains
	// its machine in the same transaction. A draining record keeps its state and takes the reason.
	StepDrain
	// StepRelease removes a draining record's machine and that machine's token: nothing on the VM
	// leases or reports from then on. While the machine runs a job it is refused (busy), unless
	// WorkerStep.Force: then the jobs are requeued first.
	StepRelease
	// StepGone moves draining, with no machine left (StepRelease), to gone with
	// WorkerStep.Reason. Only once the VM is deleted or known absent at the provider.
	StepGone
)

// WorkerStep is one change of a cloud worker record (Store.CloudWorkerStep).
type WorkerStep struct {
	Kind   StepKind
	ID     string
	Reason string
	Force  bool
	Note   func(*api.CloudWorker)
	Event  *api.Event // emitted in the step's transaction (Org filled in)
}

// Reaped is what a reaper pass did (Store.Reap).
type Reaped struct {
	Expired  int           // running jobs whose lease expired: requeued, lost or cancelled
	Extended int           // leases given a fresh TTL because the server itself stalled
	Stalled  time.Duration // how long the server stalled, when it did (0: it did not)
}
