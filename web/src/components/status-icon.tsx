import type { JobState } from "@/lib/api/types"
import { cn } from "@/lib/utils"

const LABELS: Record<string, string> = {
  queued: "Queued",
  running: "Running",
  passed: "Passed",
  failed: "Failed",
  cancelled: "Cancelled",
  withdrawn: "Withdrawn",
  lost: "Lost",
  error: "Error",
  preempted: "Preempted, requeued",
}

/** The label for a state; unknown states (a newer server) are shown as they are. */
export const stateLabel = (s: JobState) => LABELS[s] ?? s.charAt(0).toUpperCase() + s.slice(1)

const COLOR: Record<string, string> = {
  queued: "text-st-queued",
  running: "text-st-running",
  passed: "text-st-passed",
  failed: "text-st-failed",
  cancelled: "text-st-neutral",
  withdrawn: "text-st-neutral",
  lost: "text-st-lost",
  error: "text-st-error",
  preempted: "text-st-neutral",
}

/** Linear-style state glyphs: 14px, drawn on a 14-unit grid, one colour each. */
export function StatusIcon({ state, className, size = 14 }: { state: JobState; className?: string; size?: number }) {
  const common = { width: size, height: size, viewBox: "0 0 14 14", fill: "none", "aria-hidden": true as const }
  const cls = cn("shrink-0", COLOR[state] ?? "text-st-neutral", className)
  switch (state) {
    case "preempted":
      // An arrow looping back: taken off its machine and queued again.
      return (
        <svg {...common} className={cls}>
          <path d="M11.6 7.6A4.75 4.75 0 1 1 9.9 3.2" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
          <path d="M9.4 1.1 10.3 3.4 8 4.3" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      )
    case "queued":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" strokeDasharray="2.2 2.3" />
        </svg>
      )
    case "running":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeOpacity="0.28" strokeWidth="1.5" />
          <g className="origin-center animate-spin-slow motion-reduce:animate-none">
            <path d="M7 1.25a5.75 5.75 0 0 1 5.75 5.75" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
          </g>
          <path d="M7 4a3 3 0 0 1 0 6Z" fill="currentColor" />
        </svg>
      )
    case "passed":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="6.5" fill="currentColor" />
          <path d="m4.4 7.2 1.8 1.8 3.5-3.7" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      )
    case "failed":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="6.5" fill="currentColor" />
          <path d="m4.9 4.9 4.2 4.2m0-4.2-4.2 4.2" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      )
    case "cancelled":
    case "withdrawn":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" />
          <path d="m3 11 8-8" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      )
    case "lost":
      return (
        <svg {...common} className={cls}>
          <path d="M6.13 1.9a1 1 0 0 1 1.74 0l5.3 9.6a1 1 0 0 1-.87 1.5H1.7a1 1 0 0 1-.87-1.5Z" fill="currentColor" />
          <path d="M7 5.2v3" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" />
          <circle cx="7" cy="10.4" r=".85" fill="var(--background)" />
        </svg>
      )
    case "error":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="6.5" fill="currentColor" />
          <path d="M7 3.9v3.6" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" />
          <circle cx="7" cy="10" r=".85" fill="var(--background)" />
        </svg>
      )
    default:
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" />
          <circle cx="7" cy="7" r="1.25" fill="currentColor" />
        </svg>
      )
  }
}

/** Icon plus text label, for headers and detail views. */
export function StatusLabel({ state, className }: { state: JobState; className?: string }) {
  return (
    <span className={cn("inline-flex items-center gap-1.5 text-sm font-medium", className)}>
      <StatusIcon state={state} />
      <span className="text-foreground">{stateLabel(state)}</span>
    </span>
  )
}
