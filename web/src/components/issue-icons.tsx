import { BotIcon } from "lucide-react"
import { Avatar } from "@/components/bits"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import type { Assignee } from "@/lib/api/types"
import { assigneeName, priorityLabel, statusLabel } from "@/lib/issues"
import { cn } from "@/lib/utils"

const STATUS_COLOR: Record<string, string> = {
  backlog: "text-st-neutral",
  todo: "text-st-queued",
  in_progress: "text-st-lost",
  in_review: "text-st-running",
  done: "text-st-passed",
  cancelled: "text-st-neutral",
}

/** An issue status glyph, drawn on the job status glyphs' 14-unit grid: an outline that fills as
 * the issue gets further along, a filled disc once it is closed. */
export function IssueStatusIcon({ status, className, size = 14 }: { status: string; className?: string; size?: number }) {
  const common = { width: size, height: size, viewBox: "0 0 14 14", fill: "none", role: "img" as const, "aria-label": statusLabel(status) }
  const cls = cn("shrink-0", STATUS_COLOR[status] ?? "text-st-neutral", className)
  switch (status) {
    case "backlog":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" strokeDasharray="2.2 2.3" />
        </svg>
      )
    case "in_progress":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" />
          <path d="M7 3.5a3.5 3.5 0 0 1 0 7Z" fill="currentColor" />
        </svg>
      )
    case "in_review":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" />
          <path d="M7 3.5a3.5 3.5 0 1 1-3.5 3.5H7Z" fill="currentColor" />
        </svg>
      )
    case "done":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="6.5" fill="currentColor" />
          <path d="m4.4 7.2 1.8 1.8 3.5-3.7" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      )
    case "cancelled":
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="6.5" fill="currentColor" />
          <path d="m4.9 4.9 4.2 4.2m0-4.2-4.2 4.2" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      )
    default: // todo
      return (
        <svg {...common} className={cls}>
          <circle cx="7" cy="7" r="5.75" stroke="currentColor" strokeWidth="1.5" />
        </svg>
      )
  }
}

/** A priority glyph: signal bars, a filled square for urgent, a dash for none. */
export function PriorityIcon({ priority, className, size = 14 }: { priority: string; className?: string; size?: number }) {
  const common = { width: size, height: size, viewBox: "0 0 14 14", fill: "none", role: "img" as const, "aria-label": priorityLabel(priority) }
  if (priority === "urgent")
    return (
      <svg {...common} className={cn("shrink-0 text-st-failed", className)}>
        <rect x="1.25" y="1.25" width="11.5" height="11.5" rx="3" fill="currentColor" />
        <path d="M7 3.9v3.6" stroke="var(--background)" strokeWidth="1.5" strokeLinecap="round" />
        <circle cx="7" cy="10" r=".85" fill="var(--background)" />
      </svg>
    )
  const lit = priority === "high" ? 3 : priority === "medium" ? 2 : priority === "low" ? 1 : 0
  if (lit === 0)
    return (
      <svg {...common} className={cn("shrink-0 text-faint", className)}>
        <path d="M2.5 7h1.6M6.2 7h1.6M9.9 7h1.6" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
      </svg>
    )
  return (
    <svg {...common} className={cn("shrink-0 text-muted-foreground", className)}>
      {[0, 1, 2].map((i) => (
        <rect key={i} x={2 + i * 3.8} y={8 - i * 3} width="2.4" height={4 + i * 3} rx=".6" fill="currentColor" opacity={i < lit ? 1 : 0.25} />
      ))}
    </svg>
  )
}

/** Who works on an issue: a person's initials in a circle, an agent session's in a square. */
export function AssigneeAvatar({ a, className, tooltip = true }: { a?: Assignee | null; className?: string; tooltip?: boolean }) {
  if (!a) {
    return <span className={cn("inline-flex size-[18px] shrink-0 rounded-full border border-dashed border-faint/70", className)} aria-label="Unassigned" role="img" />
  }
  const name = assigneeName(a)
  const av = <Avatar name={name} className={cn(a.kind === "agent" && "rounded-[5px] bg-accent text-foreground/80", className)} />
  if (!tooltip) return av
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="inline-flex shrink-0" data-assignee={a.kind} aria-label={name}>
          {av}
        </span>
      </TooltipTrigger>
      <TooltipContent side="left" className="flex-col items-start gap-0.5">
        {a.kind === "agent" ? (
          <>
            <span className="inline-flex items-center gap-1">
              <BotIcon className="size-3" />
              {name}
            </span>
            {(a.session_title || a.session) && <span className="text-muted-foreground">{a.session_title || a.session}</span>}
          </>
        ) : (
          <span>{name}</span>
        )}
      </TooltipContent>
    </Tooltip>
  )
}

/** An issue label: free-form text, a hairline border, no colour. */
export function IssueLabel({ label, className }: { label: string; className?: string }) {
  return (
    <span className={cn("inline-flex h-5 max-w-32 shrink-0 items-center truncate rounded-[5px] border border-border px-1.5 text-2xs text-muted-foreground", className)} title={label} data-label={label}>
      <span className="truncate">{label}</span>
    </span>
  )
}
