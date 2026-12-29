// The API, one function per operation (internal/api/ops.go), returning the operation's own types.
import { json, raw, upload, type Query } from "./http"
import type {
  AgentSession,
  Approval,
  ApprovalMark,
  ApplyResult,
  ApproveRequest,
  Attachment,
  BudgetOverride,
  Issue,
  IssueActivity,
  IssueCreate,
  IssueFacets,
  IssueFilter,
  IssuePage,
  IssueUpdate,
  CancelResult,
  CloudConfig, CloudStatus,
  InviteResult,
  Group,
  Job,
  JobFilter,
  JobStats,
  LogChunk,
  Machine,
  MachineRequest,
  Me,
  NextRelease,
  PitlaneEvent,
  Project,
  ProjectImage,
  Profile,
  ProjectVersion,
  SessionInfo,
  Settings,
  Token,
  Savings,
  Usage,
  Work,
} from "./types"

const enc = encodeURIComponent

function labelQuery(labels?: Record<string, string>): string[] | undefined {
  const l = Object.entries(labels ?? {}).map(([k, v]) => `${k}=${v}`)
  return l.length ? l : undefined
}

// ---- session ----
export const sessionGet = () => json<SessionInfo>("GET", "/v1/session", { quiet401: true })
export const sessionCreate = (token: string) => json<SessionInfo>("POST", "/v1/session", { body: { token }, quiet401: true })
export const sessionDelete = () => json<void>("DELETE", "/v1/session")
export const me = () => json<Me>("GET", "/v1/me")

// ---- jobs ----
/** jobs.list, brief: without what no list shows (jobs.get has the whole job). */
export const jobsList = (f: JobFilter = {}) =>
  json<Job[] | null>("GET", "/v1/jobs", { query: { state: f.states, project: f.project, label: labelQuery(f.labels), limit: f.limit, before: f.before, brief: true } }).then((j) => j ?? [])
export const jobsStats = (f: { project?: string; labels?: Record<string, string>; hours?: number } = {}) =>
  json<JobStats>("GET", "/v1/jobs/stats", { query: { project: f.project, label: labelQuery(f.labels), hours: f.hours } })
export const agentsList = (hours?: number) => json<AgentSession[] | null>("GET", "/v1/agents", { query: { hours } }).then((a) => a ?? [])
export const jobsGet = (id: string) => json<Job>("GET", `/v1/jobs/${enc(id)}`)
export const jobsCancel = (id: string, reason?: string) => json<CancelResult>("POST", `/v1/jobs/${enc(id)}/cancel`, { body: { reason } })
export const groupsGet = (id: string) => json<Group>("GET", `/v1/groups/${enc(id)}`)
export const groupsCancel = (id: string, reason?: string) => json<CancelResult>("POST", `/v1/groups/${enc(id)}/cancel`, { body: { reason } })
export const groupsRetry = (id: string, shard?: number) => json<Group>("POST", `/v1/groups/${enc(id)}/retry`, { body: { shard } })
export const jobsPrioritize = (id: string) => json<Job>("POST", `/v1/jobs/${enc(id)}/prioritize`)
export const outputsGet = (id: string) => json<Record<string, string> | null>("GET", `/v1/jobs/${enc(id)}/outputs`).then((o) => o ?? {})

/** logs.get: bytes from offset; long-polls up to waitMs for more bytes or a state other than state. */
export async function logsGet(id: string, offset: number, o: { waitMs?: number; state?: string; signal?: AbortSignal } = {}): Promise<LogChunk> {
  const q: Query = { offset, wait_ms: o.waitMs, state: o.state }
  const res = await raw("GET", `/v1/jobs/${enc(id)}/log`, { query: q, signal: o.signal })
  const bytes = new Uint8Array(await res.arrayBuffer())
  return {
    bytes,
    state: res.headers.get("X-Pitlane-State") ?? "",
    attempt: Number(res.headers.get("X-Pitlane-Attempt") ?? 0),
    machine: res.headers.get("X-Pitlane-Machine") ?? "",
    size: Number(res.headers.get("X-Pitlane-Log-Size") ?? 0),
  }
}

// ---- work ----
/** work.list; with limit, at most that many items of each stage. */
export const workList = (project?: string, limit?: number) => json<Work>("GET", "/v1/work", { query: { project, limit } })
export const releasesNext = (project: string) => json<NextRelease>("GET", `/v1/projects/${enc(project)}/release`)

// ---- approvals ----
const approvalPath = (project: string, subject: string) => `/v1/projects/${enc(project)}/approvals/${enc(subject)}`
export const approvalsList = (state: "pending" | "decided" | "all", o: { project?: string; limit?: number; before?: string } = {}) =>
  json<Approval[]>("GET", "/v1/approvals", { query: { state, project: o.project, limit: o.limit, before: o.before } })
export const approvalsGet = (project: string, subject: string) => json<Approval>("GET", approvalPath(project, subject))
export const approvalsWithdraw = (project: string, subject: string, request: number, reason: string) =>
  json<Approval>("POST", `${approvalPath(project, subject)}/withdraw`, { body: { request, reason } })
/** approvals.decide, naming the request, evidence and head commit the card showed: the server
 * refuses (conflict) when any changed, and only a person's web session may decide. */
export const approvalsDecide = (
  project: string,
  subject: string,
  d: { decision: "approved" | "changes_requested"; comment?: string; request: number; evidence: number; head_sha?: string; marks?: NewMark[] },
) =>
  json<Approval>("POST", `${approvalPath(project, subject)}/decide`, { body: d })
/** A mark as a decision sends it: the server numbers them in order. */
export type NewMark = Pick<ApprovalMark, "attachment" | "shape" | "x" | "y" | "w" | "h" | "points" | "text">
/** The URL of a stored attachment's file (the session cookie authenticates it). */
export const attachmentUrl = (id: string) => `/v1/attachments/${enc(id)}`

// ---- issues ----
const issuePath = (key: string) => `/v1/issues/${enc(key)}`
/** issues.list: one page, from cursor; next is the cursor of the page after it. */
export const issuesList = (f: IssueFilter = {}, o: { cursor?: string; limit?: number } = {}) =>
  json<IssuePage>("GET", "/v1/issues", {
    query: { project: f.project, status: f.status, priority: f.priority, label: f.label, assignee: f.assignee, q: f.q, deps: f.deps, cursor: o.cursor, limit: o.limit },
  }).then((r): IssuePage => ({ issues: r.issues ?? [], next: r.next || undefined }))
/** issues.get; with before, the activity entries before that seq (the latest activityLimit of them). */
export const issuesGet = (key: string, o: { before?: number; activityLimit?: number } = {}) =>
  json<Issue>("GET", issuePath(key), { query: { before: o.before, activity_limit: o.activityLimit } })
/** issues.facets: the labels and assignees of the issues the caller may read, with counts. */
export const issuesFacets = (project?: string, status?: string) => json<IssueFacets>("GET", "/v1/issues/facets", { query: { project, status } })
export const issuesCreate = (project: string, r: IssueCreate) => json<Issue>("POST", `/v1/projects/${enc(project)}/issues`, { body: r })
export const issuesUpdate = (key: string, r: IssueUpdate) => json<Issue>("POST", issuePath(key), { body: r })
export const issuesComment = (key: string, body: string) => json<IssueActivity>("POST", `${issuePath(key)}/comments`, { body: { body } })
/** issues.attach: a file for the issue's body, or with comment (its seq) for one of its comments. */
export const issuesAttach = (key: string, file: Blob, o: { comment?: number; caption?: string } = {}) =>
  upload<Attachment>(`${issuePath(key)}/attachments`, file, { comment: o.comment, caption: o.caption })

/** issues.block: key waits for blocker (same project); a loop is refused (conflict). */
export const issuesBlock = (key: string, blocker: string) => json<Issue>("POST", `${issuePath(key)}/blocked_by`, { body: { issue: blocker } })
export const issuesUnblock = (key: string, blocker: string) => json<Issue>("DELETE", `${issuePath(key)}/blocked_by`, { query: { issue: blocker } })

// ---- cloud overflow ----
/** cloud.status, with at most `removed` of the workers gone lately. */
export const cloudStatus = (removed?: number) => json<CloudStatus>("GET", "/v1/cloud", { query: { removed } })
export const cloudConfigGet = () => json<CloudConfig>("GET", "/v1/cloud/config")
export const cloudConfigPut = (c: CloudConfig) => json<CloudConfig>("PUT", "/v1/cloud/config", { body: c })
export const cloudBake = (provider: string) => json<CloudStatus>("POST", "/v1/cloud/bake", { body: { provider } })
/** Without force a busy worker drains and goes once its jobs end; with it, they are requeued. */
export const cloudWorkerRemove = (name: string, force = false) => json<CloudStatus>("POST", "/v1/cloud/workers/remove", { body: { name, force } })

// ---- machines ----
export const machinesList = () => json<Machine[] | null>("GET", "/v1/machines").then((m) => m ?? [])
export const machinesInvite = (r: { labels: string[]; ttl: string; cpus?: number; memory?: string }) => json<InviteResult>("POST", "/v1/machines/invites", { body: r })
export const machinesDrain = (name: string) => json<Machine>("POST", `/v1/machines/${enc(name)}/drain`)
export const machinesPause = (name: string) => json<Machine>("POST", `/v1/machines/${enc(name)}/pause`)
export const machinesResume = (name: string) => json<Machine>("POST", `/v1/machines/${enc(name)}/resume`)
/** machines.set_budget: jobs, the CPU/memory pair, both, or reset for the machine's own budget; warnings when more than the host has. */
export const machinesSetBudget = (name: string, r: BudgetOverride | { reset: true }) =>
  json<Machine & { warnings?: string[] }>("POST", `/v1/machines/${enc(name)}/budget`, { body: r })
export const machinesRemove = (name: string) => json<void>("DELETE", `/v1/machines/${enc(name)}`)
export const machinesRequests = () => json<MachineRequest[] | null>("GET", "/v1/machines/requests").then((r) => r ?? [])
/** Approve by the verification code only (the server refuses request ids). */
export const machinesApprove = (code: string, r: ApproveRequest) => json<MachineRequest>("POST", `/v1/machines/requests/${enc(code)}/approve`, { body: r })
export const machinesReject = (ref: string) => json<MachineRequest>("POST", `/v1/machines/requests/${enc(ref)}/reject`)
export const machinesRejectSource = (source: string) =>
  json<MachineRequest[] | null>("POST", "/v1/machines/requests/reject_source", { body: { source } }).then((r) => r ?? [])

// ---- projects ----
export const projectsList = () => json<Project[] | null>("GET", "/v1/projects").then((p) => p ?? [])
export const projectsGet = (name: string) => json<Project>("GET", `/v1/projects/${enc(name)}`)
export const projectsHistory = (name: string) => json<ProjectVersion[] | null>("GET", `/v1/projects/${enc(name)}/history`).then((h) => h ?? [])
export const projectsApply = (name: string, yaml: string, dryRun: boolean) =>
  json<ApplyResult>("POST", `/v1/projects/${enc(name)}/apply`, { body: { yaml, dry_run: dryRun } })
export const projectsRollback = (name: string, version: number) => json<ApplyResult>("POST", `/v1/projects/${enc(name)}/rollback`, { body: { version } })

// ---- settings, tokens, events, usage ----
export const settingsGet = () => json<Settings>("GET", "/v1/settings")
export const profilesList = (project?: string) => json<Profile[] | null>("GET", "/v1/profiles", { query: { project } }).then((p) => p ?? [])
export const settingsPut = (s: Settings) => json<Settings>("PUT", "/v1/settings", { body: s })
export const tokensList = () => json<Token[] | null>("GET", "/v1/tokens").then((t) => t ?? [])
export const tokensCreate = (name: string, scopes: string[]) => json<Token>("POST", "/v1/tokens", { body: { name, scopes } })
export const tokensRevoke = (name: string) => json<void>("DELETE", `/v1/tokens/${enc(name)}`)
export const eventsList = (o: { since?: number; before?: number; types?: string[]; job?: string; limit?: number; newest?: boolean } = {}) =>
  json<PitlaneEvent[] | null>("GET", "/v1/events/list", { query: { since: o.since, before: o.before, types: o.types, job: o.job, limit: o.limit, newest: o.newest } }).then((e) => e ?? [])
export const imagesList = (project?: string) => json<ProjectImage[] | null>("GET", "/v1/images", { query: { project } }).then((i) => i ?? [])
export const imagesDelete = (key: string, platform?: string) =>
  json<ProjectImage[] | null>("DELETE", `/v1/images/${enc(key)}`, { query: { platform: platform?.replace("/", "-") } }).then((i) => i ?? [])
export const usageReport = (from?: string) => json<Usage>("GET", "/v1/usage", { query: { from } })
export const savingsReport = (from?: string) => json<Savings>("GET", "/v1/savings", { query: { from } })
