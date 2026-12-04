// Serving order, and a fallback for "why is this job waiting" when the server does not send
// wait_reason (older servers): the scheduler's rules (docs/architecture.md §3) applied to jobs,
// machines and settings in the browser.
import type { Job, Machine, Settings } from "@/lib/api/types"
import { jobTotal, parseSize } from "@/lib/api/types"
import { formatBytes, formatCpus, parseDuration } from "@/lib/format"

/** Higher priority first, then oldest first (FIFO). */
export function servingOrder(queued: Job[]): Job[] {
  return queued.slice().sort((a, b) => b.priority - a.priority || a.seq - b.seq)
}

export interface WaitReason {
  short: string // for the table: "Needs 5.5 CPU"
  detail: string // for a tooltip
  kind: "class" | "capacity" | "labels" | "reserved" | "reserving" | "machines" | "next"
}

export function waitReasons(queued: Job[], running: Job[], machines: Machine[], settings: Settings, nowMs: number): Map<string, WaitReason> {
  const out = new Map<string, WaitReason>()
  const order = servingOrder(queued)
  const usable = machines.filter((m) => m.online && m.state === "active")
  const classRunning = (c: string) => running.filter((j) => j.spec.cost.class === c).length
  const hasLabels = (m: Machine, req?: string[] | null) => (req ?? []).every((l) => (m.labels ?? []).includes(l))
  const fitsFree = (m: Machine, cpu: number, mem: number) => m.free_cpus >= cpu && m.free_memory >= mem
  const fitsBudget = (m: Machine, cpu: number, mem: number) => m.budget.cpus >= cpu && parseSize(m.budget.memory) >= mem
  const reserveAfter = parseDuration(settings.reserve_after)
  let reserved: { machine: string; job: Job } | undefined

  for (const [i, j] of order.entries()) {
    const { cpus, memory } = jobTotal(j.spec)
    const need = `${formatCpus(cpus)} CPU · ${formatBytes(memory)}`
    const cls = j.spec.cost.class
    const limit = cls ? settings.limits?.[cls] : undefined
    if (cls && limit !== undefined && classRunning(cls) >= limit) {
      out.set(j.id, { kind: "class", short: `Class ${cls} at limit`, detail: `At most ${limit} ${cls} job${limit === 1 ? "" : "s"} run at once across all machines; ${classRunning(cls)} running now.` })
      continue
    }
    const candidates = usable.filter((m) => hasLabels(m, j.spec.requires))
    if (candidates.length === 0) {
      const any = machines.some((m) => hasLabels(m, j.spec.requires))
      out.set(j.id, any
        ? { kind: "machines", short: "No active machine", detail: "Every machine that could run this is offline, draining or paused." }
        : { kind: "labels", short: `Needs label ${(j.spec.requires ?? []).join(", ")}`, detail: "No machine has these labels." })
      continue
    }
    if (!candidates.some((m) => fitsBudget(m, cpus, memory))) {
      out.set(j.id, { kind: "capacity", short: "Too big for any machine", detail: `Needs ${need}; no machine has that budget.` })
      continue
    }
    const open = candidates.filter((m) => m.name !== reserved?.machine)
    if (open.some((m) => fitsFree(m, cpus, memory))) {
      out.set(j.id, { kind: "next", short: "Next to start", detail: "A machine has room; it starts on the next lease poll." })
      continue
    }
    const waited = nowMs - Date.parse(j.created_at)
    if (i === 0 && !reserved && reserveAfter > 0 && waited > reserveAfter) {
      const best = candidates.filter((m) => fitsBudget(m, cpus, memory)).sort((a, b) => b.free_cpus - a.free_cpus)[0]!
      reserved = { machine: best.name, job: j }
      out.set(j.id, { kind: "reserving", short: `Holding ${best.name}`, detail: `Queued longer than reserve_after (${settings.reserve_after}): ${best.name} takes no jobs queued behind this one until it fits. Needs ${need}.` })
      continue
    }
    const maxFree = Math.max(...candidates.map((m) => m.free_cpus))
    if (reserved && candidates.some((m) => m.name === reserved!.machine && fitsFree(m, cpus, memory))) {
      out.set(j.id, { kind: "reserved", short: `${reserved.machine} is held for #1`, detail: `Fits ${reserved.machine}, but that machine is held for an older job. Needs ${need}.` })
      continue
    }
    out.set(j.id, { kind: "capacity", short: `Needs ${formatCpus(cpus)} CPU`, detail: `Needs ${need}; the most free on an active machine is ${formatCpus(maxFree)} CPU.` })
  }
  return out
}
