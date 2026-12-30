// Wire types, mirrored by hand from internal/api (types.go, machine.go). Field names are the JSON
// tags. Times are RFC 3339 strings. Go nil slices and maps can arrive as null or be omitted, so
// readers use `?? []` / `?? {}`.

export const JOB_STATES = ["queued", "running", "passed", "failed", "cancelled", "withdrawn", "lost", "error"] as const
/** A known job state; the server may add more (e.g. "preempted"), so code must tolerate others. */
export type KnownJobState = (typeof JOB_STATES)[number] | "preempted"
export type JobState = KnownJobState | (string & {})

export const FINAL_STATES: readonly string[] = ["passed", "failed", "cancelled", "withdrawn", "lost", "error"]
export const isFinal = (state: string) => FINAL_STATES.includes(state)
export const isActive = (state: string) => state === "queued" || state === "running"

export type Scope = "read" | "submit" | "operate" | "admin" | "machine" | (string & {})

/** The scopes a person's token or login can hold, lowest first; each implies the ones before. */
export const PERSON_SCOPES = ["read", "submit", "operate", "admin"] as const

export interface Cost {
  cpus: number
  memory: string
  class?: string
}

/** Builds an image from the repository at the job's commit instead of pulling one. */
export interface ImageBuildSpec {
  context: string
  dockerfile?: string
  args?: Record<string, string> | null
}

/** A build frozen into a job spec: one image key per platform. */
export interface ImageBuild {
  project: string
  context: string
  dockerfile: string
  args?: Record<string, string> | null
  keys: Record<string, string>
}

/** A named volume: its path (a shared cache), or {path, per_job} (a fresh volume per job). */
export type Cache = string | { path: string; per_job?: boolean }

/** A service's readiness check: exactly one of tcp, http and command (architecture §4). */
export interface Ready {
  tcp?: number
  http?: string
  command?: string[] | null
  timeout?: string
  interval?: string
}

export interface Service {
  image?: string
  build?: ImageBuildSpec | null
  env?: Record<string, string> | null
  command?: string[] | null
  cost?: Cost | null
  ready?: Ready | null
  caches?: Record<string, Cache> | null
  image_build?: ImageBuild | null
}

/** The check a readiness spec runs, in a few words: "tcp 5432", "http /health", "command pg_isready". */
export function readyLabel(r: Ready): string {
  if (r.tcp) return `tcp ${r.tcp}`
  if (r.http) {
    try {
      return `http ${new URL(r.http).pathname}`
    } catch {
      return "http"
    }
  }
  if (r.command?.length) return `command ${r.command[0]}`
  return "check"
}

export interface ScopeSpec {
  image?: string
  build?: ImageBuildSpec | null
  command?: string
  allow_command?: boolean
  cost: Cost
  requires?: string[] | null
  services?: Record<string, Service> | null
  env?: Record<string, string> | null
  /** Added to the project's caches; the same name takes the scope's entry. */
  caches?: Record<string, Cache> | null
  timeout?: string
  /** Fan a run out into this many shard jobs (PITLANE_SHARD of PITLANE_SHARDS). */
  shards?: number
  /** What one shard asks for, in place of cost. */
  shard_cost?: Cost
  cache?: boolean
}

export interface ProjectSpec {
  project: string
  image?: string
  build?: ImageBuildSpec | null
  caches?: Record<string, Cache> | null
  env?: Record<string, string> | null
  setup?: string[] | null
  timeout?: string
  outputs_max?: string
  scopes: Record<string, ScopeSpec> | null
  vcs?: VCSSpec | null
  issues?: IssuesSpec | null
}

/** ProjectSpec.issues: the key of its issue ids and who may read them. */
export interface IssuesSpec {
  key?: string
  /** The lowest scope that may read (and, from submit up, write) its issues: read, submit (default) or operate. */
  expose?: "read" | "submit" | "operate" | (string & {})
}

/** ProjectSpec.vcs: the project's repository host, for the Work view. */
export interface VCSSpec {
  provider: string
  repo: string
  default_branch?: string
  release?: { convention: string; tag_pattern?: string } | null
  /** The lowest scope that may read its pull requests: "operate" (default) or "read". */
  expose?: "read" | "operate" | (string & {})
}

export interface Project {
  org: string
  name: string
  version: number
  spec: ProjectSpec
  applied_by: string
  applied_at: string
}

/** projects.history entry: the version, its YAML and the diff against the version before. */
export interface ProjectVersion extends Project {
  yaml: string
  diff: string
}

export interface ApplyResult {
  project: Project
  changed: boolean
  diff: string
  dry_run: boolean
  note?: string
}

export interface Settings {
  limits: Record<string, number> | null
  lease_ttl: string
  max_attempts: number
  log_max: string
  retention: string
  outputs_retention: string
  reserve_after: string
  // Smart scheduling (architecture §3).
  starve_after: string
  profile_window: number
  memory_headroom: number
  /** null: the default (1.5); 0: containers keep their declared memory limit. */
  memory_limit_factor: number | null
  cpu_overcommit: number
  pack_window: number
  hold_max: string
  fair_halflife: string
  preempt_after: string
  backfill: string
  /** on: a job waits while a machine's host, its other work counted, lacks the job's memory. */
  respect_host_memory: string
  /** on: machines without a join code may ask to join, for an admin to approve. */
  join_requests: string
  /** on: machines upgrade to the server's release one at a time, after their running jobs. */
  agent_upgrades: string
  upgrade_parallel: number
  /** Free disk a machine keeps for jobs (e.g. 15GiB); below it, it takes no new jobs. "0": off. */
  min_free_disk: string
  /** Times a job that hit an infrastructure error runs again on another machine; null: the default (2); 0: off. */
  infra_retries: number | null
  // Images built from project repositories.
  build_timeout: string
  image_max: string
  image_retention: string
  image_keep: number
  images_total_max: string
  // Synced caches.
  cache_sync_max: string
  cache_entry_max: string
  /** Machines need every one of these labels to build images (others load them). */
  build_labels?: string[] | null
  // Approvals.
  attachment_max: string
  attachments_project_max: string
  attachments_total_max: string
  approval_retention: string
  cache_ttl: string
}

/** images.list entry: one image of a project on one platform. */
export interface ProjectImage {
  project: string
  key: string
  platform: string
  tag: string
  state: "built" | "building" | "missing"
  building_on?: string
  size?: number
  sha256?: string
  /** The stored image's IDs: a machine uses its own copy only when its ID is one of them. */
  image_ids?: string[] | null
  built_by?: string
  built_job?: string
  built_at?: string | null
  created_at: string
  last_used: string
}

/** Where a job's built image came from. */
export interface JobImage {
  tag: string
  source: "built" | "loaded" | "local"
  built_by?: string
  build_ms?: number
}

export interface JobSpec {
  image: string
  image_build?: ImageBuild | null
  caches?: Record<string, Cache> | null
  env?: Record<string, string> | null
  setup?: string[] | null
  command: string
  services?: Record<string, Service> | null
  cost: Cost
  requires?: string[] | null
  timeout_s: number
  outputs_max: number
}

/** An amount of CPU (cores) and memory (bytes): api.Resources. */
export interface Resources {
  cpus: number
  memory: number
}

/** A cost learned from a scope's recent successful runs (api.Estimate). */
export interface Estimate {
  cpus: number // p75 of each passed run's p95 CPU
  memory: number // bytes: p90 of peak memory x memory_headroom
  duration_s: number // p75 of wall time
  duration_p90_s: number
  samples: number // runs measured, passed or failed (memory learns from both)
  passed: number // of which passed (CPU and duration); the estimate is used from 3 on
}

/** What the last attempt measured (api.JobUsage). */
export interface JobUsage {
  peak_memory: number
  avg_cpus: number
  p95_cpus: number
  duration_ms: number
  samples: number
}

/** profiles.list entry. */
export interface Profile {
  project: string
  scope: string
  command_hash?: string
  declared: Resources
  estimate: Estimate
  active: boolean
  sched_cost: Resources
}

export interface Job {
  id: string
  org: string
  seq: number
  project: string
  scope: string
  commit: string
  project_version: number
  spec: JobSpec
  labels?: Record<string, string> | null
  title?: string
  description?: string
  branch?: string
  repo?: string
  priority: number
  dedupe_key?: string
  handoff?: boolean
  /** Set on a shard: its group's id, its place (1..shards) and the shard count. */
  group?: string
  shard?: number
  shards?: number
  state: JobState
  attempt: number
  machine?: string
  exit_code?: number | null
  reason?: string
  submitted_by: string
  created_at: string
  started_at?: string | null
  finished_at?: string | null
  cancel_requested?: boolean
  preemptible?: boolean
  /** The machine was asked to stop it for a higher-priority job. */
  preempt_requested?: boolean
  /** Times it was preempted and requeued. */
  preemptions?: number
  /** Times it was killed for memory below its declared limit and requeued at its declared memory. */
  oom_retries?: number
  /** Times it ran again after an infrastructure error, and the machines that failed it so (it no longer goes there). */
  infra_retries?: number
  infra_excluded?: string[]
  /** What a running attempt does, as its machine last reported: setup, services or running. */
  phase?: "setup" | "services" | "running" | (string & {})
  /** Why a queued job waits: the scheduler's explanation. */
  wait_reason?: string
  /** When and where a queued job is predicted to start. */
  estimated_start?: string | null
  estimated_machine?: string
  /** Set while cloud overflow is on and the org's own machines would leave it waiting past the threshold, the time it waited so far counted; own_wait_s is that wait in all (0: none of them could run it). */
  overflow?: boolean
  own_wait_s?: number
  /** What the scheduler counts it as taking: min(declared, estimate), floored; frozen at lease. */
  sched_cost?: Resources | null
  /** The learned estimate of its scope. */
  estimate?: Estimate | null
  /** What its last attempt measured. */
  usage?: JobUsage | null
  /** Where the last attempt's built image came from. */
  image?: JobImage | null
  fingerprint?: string
  cached_from?: string
}

/** agents.list entry: an agent session and its recent jobs. */
export interface AgentJob {
  id: string
  seq: number
  project: string
  scope: string
  title?: string
  state: JobState
  branch?: string
  created_at: string
  started_at?: string | null
  finished_at?: string | null
}

export interface AgentSession {
  key: string
  agent?: string
  session?: string
  session_title?: string
  model?: string
  link?: string
  token: string
  branch?: string
  last_activity: string
  current?: AgentJob | null
  passed: number
  failed: number
  running: number
  queued: number
  jobs: AgentJob[] | null
}

export interface JobFilter {
  states?: string[]
  project?: string
  labels?: Record<string, string>
  limit?: number
  /** Only jobs with a lower seq: the next page starts before the last one listed. */
  before?: number
}

/** One run of a sharded scope: the parent of its shard jobs. */
export interface Group {
  id: string
  org: string
  project: string
  scope: string
  commit: string
  project_version: number
  state: JobState
  shards: number
  labels?: Record<string, string> | null
  title?: string
  description?: string
  branch?: string
  repo?: string
  priority: number
  submitted_by: string
  created_at: string
  started_at?: string | null
  finished_at?: string | null
  /** The latest job of each shard, in shard order. */
  jobs: Job[] | null
  counts: Record<string, number> | null
  cached?: number
}

export interface CancelResult {
  cancelled: string[] | null
  stopping: string[] | null
}

export interface Budget {
  cpus: number
  memory: string
  jobs?: number
}

export type BudgetOverride = Budget | { jobs: number; cpus?: never; memory?: never }

export type MachineState = "active" | "draining" | "paused" | (string & {})

export interface MachineUpgrade {
  version: string
  /** waiting | downloading | draining | installing | failed */
  state: string
  error?: string
  since: string
}

export interface Machine {
  org: string
  name: string
  /** Where the machine is in the rollout of the server's release; absent when not upgrading. */
  upgrade?: MachineUpgrade
  /** The budget in force: the machine's own with any server overrides applied. */
  budget: Budget
  /** The machine's own budget (its agent config), as it last reported it. */
  machine_budget?: Budget
  /** Set on the server (machines.set_budget): wins over the machine's own until reset. */
  budget_override?: BudgetOverride
  /** Its agent applies a budget set on the server; without it (older agents) the budget in force is at most its own. */
  server_budget?: boolean
  labels: string[] | null
  platform: string
  version: string
  state: MachineState
  online: boolean
  waiting: boolean
  jobs: string[] | null
  free_cpus: number
  free_memory: number // bytes
  free_jobs?: number // absent without a job limit
  last_seen: string
  /** The whole host by the agent's latest sample (absent from older agents). */
  host?: HostStats
  /** The min_free_disk setting in force, bytes (absent when off or from older servers). */
  min_free_disk?: number
  /** The disk jobs fill against min_free_disk: low below twice it, critical below it (no new jobs). */
  disk_state?: "low" | "critical"
  /** Why its container runtime does not answer its agent, by a fresh sample: it takes no jobs until it does. */
  unhealthy?: string
  /** Infrastructure errors in a row (any jobs); a command that starts resets it. */
  infra_errors?: number
  /** Kept from jobs after infrastructure errors in a row, until a trial job's command starts or someone resumes it. */
  quarantine?: Quarantine
  /** Who last paused, resumed or drained it, and when. */
  state_by?: string
  state_at?: string
  /** The cloud worker the server started this machine as (cloud.status). */
  cloud_worker?: string
}

/** cloud.config_get / cloud.config_put. Durations like "1h", "90s"; empty means the default. */
export interface CloudConfig {
  enabled: boolean
  max_workers?: number
  scale_up_when_wait_exceeds?: string
  cooldown?: string
  min_lifetime?: string
  providers: CloudProviderConfig[] | null
}

export interface CloudProviderConfig {
  name: string
  kind: string
  priority?: number
  max_workers?: number
  /** The vCPUs of its workers together, at most (e.g. the account's quota); 0 or absent: no cap. */
  max_cpus?: number
  idle_timeout?: string
  boot_timeout?: string
  /** New workers boot from a ready prepared disk of their jobs' project; off or absent: from the release image. */
  warm_boot?: boolean
  labels?: string[]
  sizes?: { name: string; cpus?: number; memory?: string; cost_per_hour?: number }[]
  /** Write-only: empty keeps the stored one. */
  credential?: string
  credential_set?: boolean
  ubicloud?: { project_id: string; location?: string; [k: string]: unknown }
}

/** A worker the server started at a cloud provider (cloud.status). */
export interface CloudWorker {
  name: string
  provider: string
  size: string
  /** The provider's id of its VM. */
  id?: string
  image?: string
  state: "creating" | "starting" | "joined" | "draining" | "gone"
  /** The VM of an image build (bake): it counts against the caps until it is gone, and never joins, but for a prepared disk's build (warm), which runs only the job pinned to it. */
  bake?: boolean
  /** The project of a prepared disk: the one a build (bake) makes it for, or the one whose disk a worker booted from (image). */
  warm?: string
  /** Why it was started, drained or removed. */
  reason?: string
  /** Why its last lookup or delete at the provider failed; the loop retries each pass. */
  last_error?: string
  cpus: number
  memory: number
  cost_per_hour?: number
  created_at: string
  joined_at?: string
  first_lease_at?: string
  idle_since?: string
  gone_at?: string
  /** When its create call answered unclearly (a timeout): the VM may still appear for a while. */
  unclear_at?: string
  /** The provider takes it back then (a spot interruption). */
  ends_at?: string
  boot_s?: number
  first_lease_s?: number
  /** The queued jobs it was started for, and the longest they would wait for the org's own machines (0: none of them can run them). */
  jobs?: string[]
  wait_s?: number
  /** When the loop deletes it: not joined by then (starting), or idle until then. */
  remove_at?: string
  /** The provider never confirmed its VM: it keeps its slot until then, as one may still appear. */
  held_until?: string
}

export interface CloudProviderStatus {
  name: string
  kind: string
  workers: number
  image?: string
  bake?: string
  bake_error?: string
  backoff_until?: string
  last_error?: string
  credential_set?: boolean
  region?: string
  idle_timeout?: string
  /** The sizes its workers may have, and all its kind offers; smallest first. */
  sizes?: CloudSize[]
  offered?: CloudSize[]
  /** Its live workers' vCPUs together, and its max_cpus (absent: no cap). */
  cpus?: number
  max_cpus?: number
  /** The prepared disks of the projects with a warm block. */
  warm?: WarmDisk[]
  /** Its warm_boot: whether new workers boot from a ready version of warm. */
  warm_boot?: boolean
}

/** A project's prepared disk at a provider: its versions as last listed, and its build. */
export interface WarmDisk {
  project: string
  versions: { version: string; ready: boolean; mib?: number; commit?: string }[]
  listed_at?: string
  build?: string
  build_error?: string
  list_error?: string // why the last listing of its versions failed
}

export interface CloudSize {
  name: string
  cpus?: number
  memory?: string
  cost_per_hour?: number
}

export interface CloudStatus {
  enabled: boolean
  workers: CloudWorker[] | null
  /** How many workers went in the last 7 days and what they cost, also those not in workers. */
  removed?: number
  removed_cost?: number
  providers: CloudProviderStatus[] | null
  decision?: string
  decided_at?: string
  boot_median_s?: number
  last_error?: string
  notes?: string[]
  /** scale_up_when_wait_exceeds, resolved; and the cap on workers at once. */
  wait_exceeds?: string
  max_workers?: number
  /** What the loop deleted at the providers lately, and why (oldest first). */
  actions?: { at: string; text: string }[]
}

export interface Quarantine {
  reason: string // the last infrastructure error
  since: string
  /** When it gets one trial job. */
  until: string
  wait: string // e.g. "15m"; doubles after a failed trial, at most 2h
  /** The wait is over: its next job is the trial. */
  trial?: boolean
}

/** One sample of a machine's whole host, Pitlane's jobs and everything else. Fields the agent could not read are absent. */
export interface HostStats {
  sampled_at: string // when the server received it
  /** Set while the machine's owner keeps it from taking jobs (availability.yaml on the machine). */
  availability?: { state: "paused" | "off_schedule" | (string & {}); until?: string }
  stale?: boolean // older than a minute
  cpu_percent?: number // 0-100 of all logical CPUs
  cpus?: number
  load1?: number
  load5?: number
  load15?: number
  mem_total?: number // bytes
  mem_used?: number
  /** The disk jobs fill: the runtime's data disk, its VM's on macOS; under WSL2 its free space is at most the Windows drive's. */
  disk_total?: number
  disk_free?: number
  /** The host's own disk when it is not the one jobs fill: the Mac's (the runtime is a VM), or under WSL2 the Windows drive. */
  host_disk_total?: number
  host_disk_free?: number
  /** Names the host's disk when the platform does not: "Windows" under WSL2. */
  host_disk_name?: string
  /** macOS: the container runtime's VM, which caps the jobs. */
  runtime_cpus?: number
  runtime_mem_total?: number
  /** Set while the agent's check of its container runtime fails. */
  runtime_error?: string
}

/** A pending join request (machines.requests, admin): a machine without a code asked to join. */
export interface MachineRequest {
  id: string
  verify: string // e.g. KITE-4821, shown on the machine too
  state: string
  name: string
  budget: Budget
  labels: string[] | null
  platform: string
  version: string
  install_id?: string
  source: string // the address it came from
  created_at: string
  expires_at: string
  decided_by?: string
}

/** machines.approve overrides; empty fields keep what the machine asked for. */
export interface ApproveRequest {
  name?: string
  budget?: Partial<Budget>
  labels?: string[]
}

/** machines.invite result. install_command and friends come from newer servers only. */
export interface InviteResult {
  code: string
  expires_at: string
  labels?: string[] | null
  server: string
  /** The server's TLS key pin (sha256//…) for a self-signed https server; the commands carry it. */
  server_pin?: string
  /** Machines reach the server over its public TLS listener: no tailnet to join first. */
  public_tls?: boolean
  install_command?: string
  gh_install_command?: string
  join_command?: string
  steps?: string[] | null
  agent_prompt?: string
  warning?: string
  /** The page to send to the computer's owner (serve.yaml join_url); the code is in its fragment. */
  join_link?: string
  windows_command?: string
  public_install_command?: string
  /** The installer gets a Tailscale key from the server: no sign-in on the machine. */
  tailnet_keys?: boolean
}

export interface Token {
  org: string
  name: string
  scopes: Scope[] | null
  created_at: string
  token?: string
}

export const EVENT_TYPES = [
  "job.queued",
  "job.started",
  "job.requeued",
  "job.finished",
  "job.cancel_requested",
  "job.prioritized",
  "job.phase",
  "job.preempted",
  "machine.joined",
  "machine.requested",
  "machine.approved",
  "machine.rejected",
  "machine.invited",
  "machine.state",
  "machine.budget",
  "machine.disk_low",
  "machine.disk_ok",
  "machine.unhealthy",
  "machine.healthy",
  "machine.quarantined",
  "machine.unquarantined",
  "machine.removed",
  "project.applied",
  "settings.changed",
  "token.created",
  "token.revoked",
  "image.built",
  "image.loaded",
  "image.deleted",
  "work.updated",
  "approval.requested",
  "approval.withdrawn",
  "approval.decided",
  "attachment.added",
  "attachment.deleted",
  "issue.created",
  "issue.updated",
  "issue.commented",
  "issue.linked",
  "issue.ready",
] as const
export type EventType = (typeof EVENT_TYPES)[number] | (string & {})

export interface PitlaneEvent {
  seq: number
  org: string
  type: EventType
  at: string
  actor?: string
  job_id?: string
  machine?: string
  project?: string
  labels?: Record<string, string> | null
  data?: Record<string, unknown> | null
}

export interface HourStat {
  hour: string
  passed: number
  failed: number
  other: number
}

export interface JobStats {
  counts: Record<string, number> | null
  since: string
  finished: Record<string, number> | null
  hourly: HourStat[] | null
}

export interface Usage {
  since: string
  until: string
  jobs: number
  job_seconds: number
  cpu_seconds: number
  gib_seconds: number
  log_bytes: number
  machines: number
}

export interface SavingsRunner {
  name: string
  cpus: number
  memory: string
  per_minute: number
  jobs: number
  minutes: number
  cost: number
}

export interface SavingsProvider {
  name: string
  cost: number
  saved: number
  per_month: number
  runners: SavingsRunner[]
  machines: { machine: string; jobs: number; minutes: number; cost: number }[]
}

export interface Savings {
  since: string
  until: string
  lifetime: boolean
  currency: string
  prices_checked?: string
  jobs: number
  minutes: number
  own_cost: number
  own_costs: { machine: string; monthly: number; currency: string; cost: number }[]
  providers: SavingsProvider[]
  days: { day: string; jobs: number; minutes: number; own_cost: number; costs: Record<string, number> }[]
  warnings?: string[]
}

export interface Me {
  name: string
  scopes: Scope[] | null
  kind: "token" | "machine" | (string & {})
  machine?: string
  auth: "bearer" | "session" | "proxy" | (string & {})
  /** The authenticating proxy, for auth "proxy" (e.g. "Cloudflare Access"). */
  via?: string
}

export interface SessionInfo {
  user: string
  scopes: Scope[] | null
  csrf: string
  expires_at?: string
  /** Set when an authenticating proxy logged the person in. */
  via?: string
  logout_url?: string
  /** This login may decide approvals: a person's proxy identity, or any session without one. */
  people?: boolean
  /** Where this login can decide instead, when it may not. */
  decide_hint?: string
}

export interface ApiErrorBody {
  code: string
  message: string
  next?: string
}

/** One read of logs.get: raw bytes plus the X-Pitlane-* headers. */
export interface LogChunk {
  bytes: Uint8Array
  state: JobState
  attempt: number
  machine: string
  size: number
}

/** Parses "6GiB", "512MiB", "1.5GiB" into bytes (api.ParseSize). */
export function parseSize(s: string | number | undefined | null): number {
  if (typeof s === "number") return s
  if (!s) return 0
  const m = /^([\d.]+)\s*(B|KiB|MiB|GiB|TiB|K|M|G|T)?$/.exec(s.trim())
  if (!m) return 0
  const mul: Record<string, number> = { B: 1, K: 1024, KiB: 1024, M: 1024 ** 2, MiB: 1024 ** 2, G: 1024 ** 3, GiB: 1024 ** 3, T: 1024 ** 4, TiB: 1024 ** 4 }
  return Number(m[1]) * (mul[m[2] ?? "B"] ?? 1)
}

/** What a job takes from a machine: its own cost plus each service's (JobSpec.Total). */
export function jobTotal(spec: JobSpec): { cpus: number; memory: number } {
  let cpus = spec.cost.cpus
  let memory = parseSize(spec.cost.memory)
  for (const svc of Object.values(spec.services ?? {})) {
    const c = svc.cost ?? { cpus: 0.5, memory: "512MiB" }
    cpus += c.cpus
    memory += parseSize(c.memory)
  }
  return { cpus, memory }
}

/** api.ScopeAllows: admin > operate > submit > read, each implying the ones below. */
export function scopeAllows(scopes: readonly string[] | null | undefined, need: string): boolean {
  if (!need) return true
  const rank = (s: string) => (PERSON_SCOPES as readonly string[]).indexOf(s)
  return (scopes ?? []).some((s) => s === need || (rank(need) >= 0 && rank(s) >= rank(need)))
}

// ---- work (work.list, releases.next) ----

/** building, testing, failed, ready, merged, released: work.list lists every stage in order. */
export type Stage = "building" | "testing" | "failed" | "ready" | "merged" | "released" | (string & {})

export interface Checks {
  state: "passing" | "failing" | "pending" | "none" | (string & {})
  passing: number
  failing: number
  pending: number
  failed?: string[] | null
  statuses_only?: boolean
  /** More checks than the sync reads: the state is failing or pending, never passing. */
  truncated?: boolean
}

export interface WorkJob {
  id: string
  seq: number
  scope: string
  title?: string
  state: JobState
  machine?: string
  created_at: string
  started_at?: string | null
  finished_at?: string | null
  wait_reason?: string
  estimated_start?: string | null
  estimated_machine?: string
  estimated_end?: string | null
}

export interface WorkAgent {
  agent?: string
  session?: string
  session_title?: string
  model?: string
  link?: string
}

export interface WorkItem {
  key: string
  stage: Stage
  reason?: string
  /** The id of the job that says most about the item (the one `reason` names). */
  lead?: string
  number?: number
  title: string
  author?: string
  url?: string
  branch: string
  base?: string
  head_sha: string
  state?: string
  labels?: string[] | null
  review?: "approved" | "changes_requested" | "review_required" | (string & {})
  reviewers?: string[] | null
  checks?: Checks | null
  jobs: WorkJob[] | null
  agent?: WorkAgent | null
  merged_at?: string | null
  released_in?: string
  updated_at: string
}

export interface VCSStatus {
  configured: boolean
  connected: boolean
  provider?: string
  repo?: string
  detail?: string
  next?: string
  synced_at?: string | null
  statuses_only?: boolean
  rate_limited_until?: string | null
  /** More pull requests than the sync reads; the most recently updated are shown. */
  truncated?: boolean
}

export interface Work {
  project: string
  status: VCSStatus
  /** total counts all of a stage's items, also those the limit left out. */
  stages: { stage: Stage; items: WorkItem[] | null; total: number }[] | null
}

export interface ReleasePR {
  number: number
  title: string
  url: string
  state: string
  version?: string
  checks?: string
}

export interface Change {
  type: string
  breaking?: boolean
  number?: number
  sha?: string
  title: string
  author?: string
  url?: string
}

export interface NextRelease {
  project: string
  convention: string
  latest_tag?: string
  current?: string
  next?: string
  /** Next is a lower bound: more commits wait than were read. */
  next_at_least?: boolean
  /** Why next is empty: "nothing to release", "no release PR open", "tags only". */
  next_note?: string
  release_pr?: ReleasePR | null
  waiting: { feat: Change[] | null; fix: Change[] | null; other: Change[] | null }
  capped?: boolean
  released: { tag: string; prs: Change[] | null }[] | null
  status: VCSStatus
}

// ---- approvals (internal/api/approvals.go) ----

export type ApprovalState = "draft" | "pending" | "approved" | "changes_requested"

/** Evidence for an approval: a stored screenshot or video (attachments.get), or a link. */
export interface Attachment {
  id: string
  project: string
  subject: string
  round: number
  kind: "image" | "video" | "preview"
  variant?: "light" | "dark"
  role?: "before" | "after"
  /** Plain text the uploader wrote. */
  caption?: string
  content_type?: string
  size?: number
  /** An external https link instead of a stored file. */
  url?: string
  uploaded_by: string
  created_at: string
}

export interface ApprovalEntry {
  seq: number
  kind: "requested" | "withdrawn" | "decided"
  reason?: string
  round: number
  at: string
  by: string
  head_sha?: string
  summary?: string
  decision?: "approved" | "changes_requested"
  comment?: string
  /** A decision's marks on the round's screenshots, and the screenshots drawn with them. */
  marks?: ApprovalMark[] | null
  marked?: MarkedImage[] | null
  source?: string
}

export interface ApprovalDecision {
  decision: "approved" | "changes_requested"
  by: string
  at: string
  head_sha?: string
  comment?: string
  marks?: ApprovalMark[] | null
  marked?: MarkedImage[] | null
}

/** A comment on a spot of a screenshot of the round decided. Coordinates are fractions (0 to 1)
 * of the screenshot's width and height, from its top left. */
export interface ApprovalMark {
  /** Its number, from 1, as drawn on the screenshot. */
  n: number
  attachment: string
  shape?: "rect" | "arrow"
  /** The box (of an arrow: the box around it). */
  x: number
  y: number
  w: number
  h: number
  /** An arrow's tail and head. */
  points?: [number, number][] | null
  /** Plain text the decider wrote. */
  text?: string
  /** The screenshot's name: its caption, role and variant. */
  screenshot?: string
}

/** A screenshot with a decision's marks drawn on it by the server (attachments.marked at path). */
export interface MarkedImage {
  attachment: string
  screenshot: string
  marks: number[]
  path: string
  size: number
}

/** approvals.list / approvals.get: one subject's approval (a pull request, or a branch). */
export interface Approval {
  id: string
  project: string
  /** pr:<number> or branch:<name> */
  subject: string
  pr?: number
  branch?: string
  title?: string
  url?: string
  pr_state?: string
  agent?: WorkAgent | null
  state: ApprovalState
  round: number
  /** The pending request's entry, which a decision names. */
  request?: number
  /** Changes to the round's attachments, which a decision names. */
  evidence: number
  /** Markdown the requester wrote. */
  summary?: string
  requested_by?: string
  requested_at?: string
  request_sha?: string
  decision?: ApprovalDecision | null
  head_sha?: string
  /** New commits since the decision (or the request). */
  stale?: boolean
  attachments: Attachment[]
  history?: ApprovalEntry[] | null
  earlier?: Attachment[] | null
  updated_at: string
  notice?: string
}

// ---- issues (internal/api/issues.go) ----

export type IssueStatus = "backlog" | "todo" | "in_progress" | "in_review" | "done" | "cancelled"
export type IssuePriority = "urgent" | "high" | "medium" | "low" | "none"

/** In the order lists group them: furthest along first, closed last. */
export const ISSUE_STATUSES: IssueStatus[] = ["in_review", "in_progress", "todo", "backlog", "done", "cancelled"]
export const OPEN_STATUSES: IssueStatus[] = ["in_review", "in_progress", "todo", "backlog"]
export const ISSUE_PRIORITIES: IssuePriority[] = ["urgent", "high", "medium", "low", "none"]
export const isOpenStatus = (s: string) => s !== "done" && s !== "cancelled"

/** Who works on an issue: a person (email or token name), or an agent session. */
export interface Assignee {
  kind: "person" | "agent"
  name?: string
  agent?: string
  session?: string
  session_title?: string
  link?: string
}

export interface IssueLink {
  kind: "pr" | "branch" | "job" | "approval" | (string & {})
  /** pr:<number>, branch:<name>, a job id, an approval subject */
  ref: string
  source: "manual" | "auto"
  by: string
  created_at: string
}

export interface IssueActivity {
  seq: number
  kind: "created" | "comment" | "status" | "priority" | "assignee" | "labels" | "title" | "body_edited" | "linked" | "unlinked" | "closed_by" | "blocked_by" | "blocks" | (string & {})
  by: string
  at: string
  body?: string
  data?: Record<string, unknown> | null
  external_id?: string
}

export interface Issue {
  project: string
  number: number
  /** "WEB-12" */
  key: string
  title: string
  body?: string
  status: IssueStatus
  priority: IssuePriority
  labels: string[] | null
  assignee?: Assignee | null
  created_by: string
  created_at: string
  updated_at: string
  closed_at?: string | null
  external?: { system: string; id: string; url?: string } | null
  revision: number
  comments: number
  links: IssueLink[] | null
  /** The issues this one waits for, and the issues that wait for it (same project), oldest first. */
  blocked_by?: IssueDep[] | null
  blocks?: IssueDep[] | null
  /** Open blockers of an open issue (0 for a closed one). Ready to start: todo and 0. */
  blocked_by_open?: number
  /** issues.get only: the latest changes and comments, oldest first. */
  activity?: IssueActivity[] | null
  /** issues.get: there are entries before the first one in activity (read them with before). */
  earlier_activity?: boolean
  /** issues.get only: round 0 is the body, a comment's seq one of its comments. */
  attachments?: Attachment[] | null
  notice?: string
}

/** The other side of a dependency: that issue's key, title and status now. */
export interface IssueDep {
  project: string
  number: number
  key: string
  title: string
  status: IssueStatus
  by: string
  created_at: string
}

/** issues.list's filters; all of them apply on the server. */
export interface IssueFilter {
  project?: string
  /** open (default), closed, all, or comma-separated statuses */
  status?: string
  priority?: string
  label?: string
  /** me, none, a person's name, or agent:<agent> */
  assignee?: string
  /** words that must all appear in the title, key or labels */
  q?: string
  /** blocked (open issues with an open blocker) or ready (todo, no open blocker) */
  deps?: string
}

/** issues.facets: labels and assignees with how many issues have each, most first. */
export interface IssueFacets {
  labels: { label: string; count: number }[] | null
  assignees: { assignee: Assignee; count: number }[] | null
}

/** A page of issues.list: next is the cursor of the page after it, when there is one. */
export interface IssuePage {
  issues: Issue[]
  next?: string
}

export interface IssueCreate {
  title: string
  body?: string
  status?: string
  priority?: string
  labels?: string[]
  /** me, a person's name, or none */
  assignee?: string
}

export interface IssueUpdate {
  title?: string
  body?: string
  status?: string
  priority?: string
  add_labels?: string[]
  remove_labels?: string[]
  assignee?: string
  /** The revision the change was made against: refused (conflict) when the issue changed since. */
  revision?: number
}
