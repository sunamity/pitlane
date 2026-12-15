import type { BudgetOverride } from "./api/types"

/** 192000 → "3m 12s"; 41000 → "41s"; 7_380_000 → "2h 3m". */
export function formatDuration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`
  const h = Math.floor(m / 60)
  return `${h}h ${String(m % 60).padStart(2, "0")}m`
}

/** Compact age: "now", "41s", "18m", "2h", "3d". */
export function formatAge(iso: string, nowMs: number): string {
  const s = Math.max(0, (nowMs - Date.parse(iso)) / 1000)
  if (s < 5) return "now"
  if (s < 60) return `${Math.floor(s)}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 86400) return `${Math.floor(s / 3600)}h`
  return `${Math.floor(s / 86400)}d`
}

/** Relative time: "now", "41s ago", "18m ago". */
export function formatAgo(iso: string, nowMs: number): string {
  const a = formatAge(iso, nowMs)
  return a === "now" ? a : `${a} ago`
}

const timeFmt = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", second: "2-digit", timeZone: "UTC" })
const dateTimeFmt = new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit", timeZone: "UTC" })
export const formatTime = (iso: string) => timeFmt.format(new Date(iso))
export const formatDateTime = (iso: string) => `${dateTimeFmt.format(new Date(iso))} UTC`

export function formatBytes(n: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"]
  let i = 0
  let v = n
  while (Math.abs(v) >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  const s = i === 0 ? String(v) : v >= 100 || Number.isInteger(v) ? v.toFixed(0) : v.toFixed(1)
  return `${s} ${units[i]}`
}

/** Memory with no unit, in GiB, for "37 / 48 GiB". */
export function formatGiB(n: number): string {
  const v = n / 1024 ** 3
  return Number.isInteger(v) ? String(v) : v.toFixed(1)
}

/** Disk space with no unit, in GiB: whole from 10 GiB, one decimal below ("4.3", "29", "926"). */
export function formatDiskGiB(n: number): string {
  const v = n / 1024 ** 3
  return v >= 10 ? String(Math.round(v)) : String(Math.round(v * 10) / 10)
}

/** CPUs: 2, 1.5, 0.25, "<0.01" for a measured trickle. */
export function formatCpus(n: number): string {
  if (Number.isInteger(n)) return String(n)
  if (n < 0.01) return "<0.01"
  return String(Number(n.toFixed(n < 1 ? 2 : 1)))
}

export function budgetText(b: BudgetOverride): string {
  const parts = b.cpus === undefined ? [] : [`${formatCpus(b.cpus)} CPU`, b.memory]
  if (b.jobs) parts.push(plural(b.jobs, "job"))
  return parts.join(" · ")
}

/** Whether every word of the search `s` occurs in `hay` (case-insensitive): the text filters. */
export function matchesWords(hay: string, s: string): boolean {
  const h = hay.toLowerCase()
  return s
    .toLowerCase()
    .split(/\s+/)
    .every((t) => h.includes(t))
}

export const shortSha = (sha: string) => sha.slice(0, 7)

export function plural(n: number, one: string, many = `${one}s`) {
  return `${n} ${n === 1 ? one : many}`
}

/** "~3m", "~1h", "soon": how long until an estimated time. */
export function formatUntil(iso: string, nowMs: number): string {
  const s = (Date.parse(iso) - nowMs) / 1000
  if (!(s > 30)) return "soon"
  if (s < 3600) return `~${Math.round(s / 60)}m`
  if (s < 86400) return `~${Math.round(s / 3600)}h`
  return `~${Math.round(s / 86400)}d`
}
