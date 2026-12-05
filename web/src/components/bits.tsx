import * as React from "react"
import { CheckIcon, CopyIcon, GitBranchIcon, GitCommitHorizontalIcon, GitPullRequestIcon } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { shortSha } from "@/lib/format"
import { cn } from "@/lib/utils"

/** A job label: muted key, normal value, hairline border. No colour: labels are free-form. */
export function LabelChip({ k, v, className }: { k: string; v: string; className?: string }) {
  return (
    <span
      className={cn(
        "inline-flex h-5 max-w-44 min-w-0 items-center gap-1 rounded-[5px] border border-border px-1.5 text-2xs leading-none whitespace-nowrap",
        className,
      )}
      title={`${k}=${v}`}
    >
      <span className="text-muted-foreground">{k}</span>
      <span className="truncate text-foreground/85">{v}</span>
    </span>
  )
}

const LABEL_ORDER = ["pr", "branch", "agent", "session", "thread", "requester"]

/** Labels that describe the agent session (shown on the Agents page and the job), not filters. */
export const AGENT_DETAIL_LABELS = ["session_title", "model", "link"]

/** The URL if it is http(s); labels are untrusted, so nothing else becomes a link. */
export function httpUrl(s?: string | null): string | undefined {
  return s && /^https?:\/\//i.test(s.trim()) ? s.trim() : undefined
}

export function orderedLabels(labels?: Record<string, string> | null, skip: string[] = []) {
  return Object.entries(labels ?? {})
    .filter(([k]) => !skip.includes(k))
    .sort(([a], [b]) => {
      const ia = LABEL_ORDER.indexOf(a)
      const ib = LABEL_ORDER.indexOf(b)
      return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib) || a.localeCompare(b)
    })
}

export function Labels({ labels, max = 2, skip = [] }: { labels?: Record<string, string> | null; max?: number; skip?: string[] }) {
  const entries = orderedLabels(labels, skip)
  const shown = entries.slice(0, max)
  const rest = entries.slice(max)
  return (
    <span className="flex min-w-0 items-center gap-1">
      {shown.map(([k, v]) => (
        <LabelChip key={k} k={k} v={v} />
      ))}
      {rest.length > 0 && (
        <Tooltip>
          <TooltipTrigger asChild>
            <span className="inline-flex h-5 items-center rounded-[5px] border border-border px-1 text-2xs text-muted-foreground">
              +{rest.length}
            </span>
          </TooltipTrigger>
          <TooltipContent className="flex-col items-start gap-1">
            {rest.map(([k, v]) => (
              <span key={k}>
                <span className="text-muted-foreground">{k}</span> {v}
              </span>
            ))}
          </TooltipContent>
        </Tooltip>
      )}
    </span>
  )
}

/** Initials in a neutral circle, for submitters and requesters. */
export function Avatar({ name, className }: { name: string; className?: string }) {
  const initials = name
    .split(/[-_.\s]/)
    .filter(Boolean)
    .slice(0, 2)
    .map((p) => p[0]!.toUpperCase())
    .join("")
  return (
    <span
      className={cn(
        "inline-flex size-[18px] shrink-0 items-center justify-center rounded-full bg-muted text-[9px] font-semibold text-muted-foreground ring-1 ring-border",
        className,
      )}
      aria-hidden
    >
      {initials}
    </span>
  )
}

export function useCopy() {
  const [copied, setCopied] = React.useState(false)
  const copy = React.useCallback(async (text: string, message = "Copied to clipboard") => {
    try {
      await navigator.clipboard.writeText(text)
    } catch {
      /* clipboard blocked (http, iframe); the toast still confirms the intent in the mock */
    }
    setCopied(true)
    toast(message)
    window.setTimeout(() => setCopied(false), 1400)
  }, [])
  return { copied, copy }
}

export function CopyButton({ text, label = "Copy", message, className, size = "icon-xs" }: { text: string; label?: string; message?: string; className?: string; size?: "icon-xs" | "icon-sm" }) {
  const { copied, copy } = useCopy()
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button variant="ghost" size={size} className={cn("text-muted-foreground", className)} onClick={() => copy(text, message)} aria-label={label}>
          {copied ? <CheckIcon /> : <CopyIcon />}
        </Button>
      </TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  )
}

export function CommitChip({ sha, className }: { sha: string; className?: string }) {
  const { copy } = useCopy()
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button
          type="button"
          onClick={() => copy(sha, "Commit copied")}
          className={cn(
            "inline-flex h-5 items-center gap-1 rounded-[5px] border border-border bg-subtle px-1.5 font-mono text-2xs text-foreground/85 hover:bg-hover",
            className,
          )}
        >
          <GitCommitHorizontalIcon className="size-3 text-muted-foreground" />
          {shortSha(sha)}
        </button>
      </TooltipTrigger>
      <TooltipContent className="font-mono">{sha}</TooltipContent>
    </Tooltip>
  )
}

/** What a work item or approval is: "#42" for a pull request (with the glyph when icon is set),
 * the branch glyph otherwise. */
export function SubjectRef({ pr, icon, className }: { pr?: number; icon?: boolean; className?: string }) {
  return pr ? (
    <span className={cn("inline-flex shrink-0 items-center gap-1 font-mono text-xs text-muted-foreground", className)}>
      {icon && <GitPullRequestIcon className="size-3.5" />}#{pr}
    </span>
  ) : (
    <GitBranchIcon className={cn("size-3.5 shrink-0 text-faint", className)} aria-label="branch" />
  )
}

/** A dot for live things, using the accent. */
export function LiveDot({ className }: { className?: string }) {
  return (
    <span className={cn("relative inline-flex size-1.5", className)}>
      <span className="absolute inline-flex size-full animate-ping rounded-full bg-brand opacity-50 motion-reduce:hidden" />
      <span className="relative inline-flex size-1.5 rounded-full bg-brand" />
    </span>
  )
}
