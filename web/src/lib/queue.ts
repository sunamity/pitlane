// The scheduler's view of queued jobs, as the server explains it (jobs.list and jobs.get carry
// wait_reason, estimated_start and estimated_machine; docs/architecture.md §3, Explanations).
import type { Job } from "@/lib/api/types"
import { formatUntil } from "@/lib/format"

const NEVER = Number.POSITIVE_INFINITY

/** Queued jobs, the one starting now first, then by predicted start; then priority, then oldest. */
export function byPredictedStart(queued: Job[]): Job[] {
  const at = (j: Job) => (j.wait_reason === "starting" ? 0 : j.estimated_start ? Date.parse(j.estimated_start) : NEVER)
  return queued.slice().sort((a, b) => at(a) - at(b) || b.priority - a.priority || a.seq - b.seq)
}

/** "starts ~3m on build-1": the predicted start, counted down live; "" when there is none. */
export function predictedStart(j: Job, nowMs: number): string {
  if (j.wait_reason === "starting") return j.estimated_machine ? `starting on ${j.estimated_machine}` : "starting"
  if (!j.estimated_start) return ""
  return `starts ${formatUntil(j.estimated_start, nowMs)}${j.estimated_machine ? ` on ${j.estimated_machine}` : ""}`
}

const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)

/**
 * Why a queued job waits, for a table cell: the scheduler's reason, or its live prediction when
 * the reason is the prediction itself ("starts ~3m on build-1").
 */
export function waitText(j: Job, nowMs: number): { reason: string; prediction: string } {
  const prediction = predictedStart(j, nowMs)
  const r = j.wait_reason ?? ""
  if (!r || r === "starting" || r.startsWith("starts ~")) return { reason: cap(prediction || r || "queued"), prediction: "" }
  return { reason: cap(r), prediction }
}

/** Machines whose room is kept for a waiting job (another job is "held for #N"): machine → job. */
export function heldMachines(queued: Job[]): Map<string, Job> {
  const bySeq = new Map(queued.map((j) => [j.seq, j]))
  const out = new Map<string, Job>()
  for (const j of queued) {
    const seq = /^held for #(\d+)$/.exec(j.wait_reason ?? "")?.[1]
    const head = seq ? bySeq.get(Number(seq)) : undefined
    if (head?.estimated_machine) out.set(head.estimated_machine, head)
  }
  return out
}
