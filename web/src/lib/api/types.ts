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

export type Scope = "submit" | "operate" | "admin" | "machine" | (string & {})

export interface Cost {
  cpus: number
  memory: string
  class?: string
}

export interface Service {
  image: string
  env?: Record<string, string> | null
  command?: string[] | null
  cost?: Cost | null
}

export interface ScopeSpec {
  command?: string
  allow_command?: boolean
  cost: Cost
  requires?: string[] | null
  services?: Record<string, Service> | null
  env?: Record<string, string> | null
  timeout?: string
}

export interface ProjectSpec {
  project: string
  image: string
  caches?: Record<string, string> | null
  env?: Record<string, string> | null
  setup?: string[] | null
  timeout?: string
  outputs_max?: string
  scopes: Record<string, ScopeSpec> | null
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
  reserve_after: string
}

export interface JobSpec {
  image: string
  caches?: Record<string, string> | null
  env?: Record<string, string> | null
  setup?: string[] | null
  command: string
  services?: Record<string, Service> | null
  cost: Cost
  requires?: string[] | null
  timeout_s: number
  outputs_max: number
}

/** A learned resource/duration estimate (added by the scheduler work; shape is tolerant). */
export interface Estimate {
  cpus?: number
  memory?: string | number
  duration_s?: number
  [k: string]: unknown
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
  priority: number
  dedupe_key?: string
  handoff?: boolean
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
  /** Why a queued job waits (server-computed). */
  wait_reason?: string
  /** Optional, from the scheduler work: when a queued job is expected to start. */
  estimated_start?: string | null
  /** Optional, from the scheduler work: the learned estimate next to the declared cost. */
  estimate?: Estimate | null
}

export interface JobFilter {
  states?: string[]
  project?: string
  labels?: Record<string, string>
  limit?: number
}

export interface SubmitRequest {
  project: string
  scope: string
  commit: string
  command?: string
  labels?: Record<string, string>
  title?: string
  description?: string
  priority?: number
}

export const TITLE_MAX = 120
export const DESCRIPTION_MAX = 8 * 1024

export interface CancelResult {
  cancelled: string[] | null
  stopping: string[] | null
}

export interface Budget {
  cpus: number
  memory: string
}

export type MachineState = "active" | "draining" | "paused" | (string & {})

export interface Machine {
  org: string
  name: string
  budget: Budget
  labels: string[] | null
  platform: string
  version: string
  state: MachineState
  online: boolean
  waiting: boolean
  jobs: string[] | null
  free_cpus: number
  free_memory: number // bytes
  last_seen: string
}

/** machines.invite result. install_command and friends come from newer servers only. */
export interface InviteResult {
  code: string
  expires_at: string
  labels?: string[] | null
  server: string
  install_command?: string
  gh_install_command?: string
  join_command?: string
  steps?: string[] | null
  warning?: string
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
  "job.preempted",
  "machine.joined",
  "machine.invited",
  "machine.state",
  "machine.removed",
  "project.applied",
  "settings.changed",
  "token.created",
  "token.revoked",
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

export interface Me {
  name: string
  scopes: Scope[] | null
  kind: "token" | "machine" | (string & {})
  machine?: string
  auth: "bearer" | "session" | (string & {})
}

export interface SessionInfo {
  user: string
  scopes: Scope[] | null
  csrf: string
  expires_at: string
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

/** api.ScopeAllows: admin implies operate implies submit. */
export function scopeAllows(scopes: readonly string[] | null | undefined, need: string): boolean {
  if (!need) return true
  for (const s of scopes ?? []) {
    if (s === need) return true
    if (s === "admin" && (need === "operate" || need === "submit")) return true
    if (s === "operate" && need === "submit") return true
  }
  return false
}
