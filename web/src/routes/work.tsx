import * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import {
  BotIcon,
  ChevronDownIcon,
  EyeIcon,
  EyeOffIcon,
  FolderGit2Icon,
  GitBranchIcon,
  GitMergeIcon,
  GitPullRequestIcon,
  SearchIcon,
  TagIcon,
  TriangleAlertIcon,
  UserIcon,
} from "lucide-react"
import { ApprovalRow } from "@/components/approval-card"
import { Avatar, httpUrl, SubjectRef } from "@/components/bits"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible"
import { DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { useIsMobile } from "@/hooks/use-mobile"
import { isActive, type Change, type Checks, type NextRelease, type Stage, type VCSStatus, type WorkItem, type WorkJob } from "@/lib/api/types"
import { formatAge, formatAgo, formatDateTime, formatDuration, formatUntil, matchesWords, plural, shortSha } from "@/lib/format"
import { isForbidden } from "@/lib/api/http"
import { useHotkeys } from "@/lib/hotkeys"
import { useSession } from "@/lib/session"
import { canSeeWork } from "@/lib/work"
import { cn, scrollBox } from "@/lib/utils"
import { FilterChip } from "@/routes/queue"

export interface WorkSearch {
  project?: string
  stage?: string
  /** An author or agent. */
  who?: string
  q?: string
}

const STAGE_LABEL: Record<string, string> = {
  building: "Building",
  testing: "Testing",
  failed: "Failed",
  ready: "Ready",
  merged: "Merged",
  released: "Released",
}

const STAGE_NOTE: Record<string, string> = {
  building: "No Pitlane job on the head commit yet, or waiting on a review",
  testing: "A job on the head commit is queued or running, or checks are pending",
  failed: "The latest job on the head commit failed, or checks fail",
  ready: "Jobs passed, checks pass, approved where a review is requested",
  merged: "Merged, not in a release tag yet",
  released: "In a release tag",
}

/** The stage glyph: the job status glyphs for the stages a job decides, git glyphs after merging. */
export function StageIcon({ stage, className }: { stage: Stage; className?: string }) {
  switch (stage) {
    case "building":
      return <StatusIcon state="queued" className={className} />
    case "testing":
      return <StatusIcon state="running" className={className} />
    case "failed":
      return <StatusIcon state="failed" className={className} />
    case "ready":
      return <StatusIcon state="passed" className={className} />
    case "merged":
      return <GitMergeIcon className={cn("size-3.5 shrink-0 text-st-neutral", className)} aria-hidden />
    case "released":
      return <TagIcon className={cn("size-3.5 shrink-0 text-st-neutral", className)} aria-hidden />
  }
  return <StatusIcon state="unknown" className={className} />
}

/** Who the item is by, as the row shows it and the Author filter selects it (and `pitlane work`
 * prints it): the agent of its jobs, else their session, else the PR's author. */
const who = (it: WorkItem) => it.agent?.agent || it.agent?.session || it.author || ""

const textMatch = (it: WorkItem, s: string) =>
  matchesWords([it.title, it.branch, it.number ? `#${it.number}` : "", it.author ?? "", it.agent?.agent ?? "", it.agent?.session_title ?? "", it.reason ?? "", ...(it.labels ?? [])].join(" "), s)

/** The status glyph of a checks summary. */
const checksIcon = (state: string) => (state === "failing" ? "failed" : state === "pending" ? "running" : "passed")

// ---- cells ----

function ChecksCell({ checks: c }: { checks?: Checks | null }) {
  if (!c || c.state === "none") return <span className="text-xs text-faint">—</span>
  const total = c.passing + c.failing + c.pending
  const text = c.state === "failing" ? `${c.failing}/${total}` : c.state === "pending" ? `${c.pending}/${total}` : String(total)
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="inline-flex items-center gap-1 text-xs text-muted-foreground tabular" data-checks={c.state}>
          <StatusIcon state={checksIcon(c.state)} size={12} />
          {text}
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-64 flex-col items-start gap-0.5">
        <span>
          Checks {c.state}: {c.passing} passing, {c.failing} failing, {c.pending} pending
        </span>
        {(c.failed ?? []).length > 0 && <span className="text-muted-foreground">Failing: {(c.failed ?? []).join(", ")}</span>}
        {c.statuses_only && <span className="text-muted-foreground">Commit statuses only: the token cannot read check runs</span>}
        {c.truncated && <span className="text-muted-foreground">More checks than the sync reads: never shown as passing</span>}
      </TooltipContent>
    </Tooltip>
  )
}

const REVIEW: Record<string, { label: string; cls: string; tip: string }> = {
  approved: { label: "Approved", cls: "text-st-passed", tip: "Approved" },
  changes_requested: { label: "Changes", cls: "text-st-failed", tip: "Changes requested" },
}

function ReviewBadge({ item: it }: { item: WorkItem }) {
  if (!it.review) return <span className="text-xs text-faint">—</span>
  const reviewers = it.reviewers ?? []
  const { label, cls, tip } = REVIEW[it.review] ?? { label: "Review", cls: "text-muted-foreground", tip: `Review requested${reviewers.length ? ` from ${reviewers.join(", ")}` : ""}` }
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className={cn("inline-flex h-5 items-center gap-1 rounded-[5px] border border-border px-1.5 text-2xs whitespace-nowrap", cls)} data-review={it.review}>
          {it.review === "review_required" && <EyeIcon className="size-3" />}
          {label}
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom">{tip}</TooltipContent>
    </Tooltip>
  )
}

/** The job that says most about the item, as the server picked it (`lead`). */
const leadJob = (it: WorkItem) => (it.jobs ?? []).find((j) => j.id === it.lead)

function jobDetail(j: WorkJob, now: number): string {
  if (j.state === "queued") return [j.wait_reason, j.estimated_start ? formatUntil(j.estimated_start, now) : ""].filter(Boolean).join(" · ") || "queued"
  if (j.state === "running" && j.started_at) {
    const run = formatDuration(now - Date.parse(j.started_at))
    return j.estimated_end ? `${run} · ends ${formatUntil(j.estimated_end, now)}` : run
  }
  return stateLabel(j.state).toLowerCase()
}

function JobCell({ item: it, now }: { item: WorkItem; now: number }) {
  const jobs = it.jobs ?? []
  const j = leadJob(it)
  if (!j) return <span className="text-xs text-faint">no job</span>
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Link
          to="/jobs/$id"
          params={{ id: j.id }}
          onClick={(e) => e.stopPropagation()}
          className="inline-flex min-w-0 items-center gap-1.5 rounded px-1 py-0.5 text-xs hover:bg-hover"
          data-work-job={j.id}
        >
          <StatusIcon state={j.state} size={12} />
          <span className="shrink-0 text-foreground/85">{j.scope}</span>
          <span className="min-w-0 truncate text-muted-foreground">{jobDetail(j, now)}</span>
          {jobs.length > 1 && <span className="shrink-0 rounded-[4px] bg-muted px-1 text-2xs text-muted-foreground">+{jobs.length - 1}</span>}
        </Link>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 flex-col items-start gap-1">
        {jobs.map((k) => (
          <span key={k.id} className="flex items-center gap-1.5">
            <StatusIcon state={k.state} size={12} />
            <span className="font-medium">{k.scope}</span>
            <span className="text-muted-foreground">
              {jobDetail(k, now)}
              {k.machine ? ` · ${k.machine}` : ""}
            </span>
          </span>
        ))}
      </TooltipContent>
    </Tooltip>
  )
}

function Who({ item: it }: { item: WorkItem }) {
  const a = it.agent
  const link = httpUrl(a?.link)
  if (a && (a.agent || a.session)) {
    const name = a.agent || a.session!
    const body = (
      <span className="inline-flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
        <BotIcon className="size-3.5 shrink-0" />
        <span className="truncate">{name}</span>
      </span>
    )
    return (
      <Tooltip>
        <TooltipTrigger asChild>{link ? <a href={link} target="_blank" rel="noreferrer noopener" onClick={(e) => e.stopPropagation()} className="min-w-0 hover:text-foreground">{body}</a> : body}</TooltipTrigger>
        <TooltipContent side="bottom" className="flex-col items-start gap-0.5">
          <span>{a.session_title || name}</span>
          <span className="text-muted-foreground">{[a.agent, a.model, a.session].filter(Boolean).join(" · ")}</span>
          {it.author && <span className="text-muted-foreground">{it.number ? `PR by ${it.author}` : `token ${it.author}`}</span>}
        </TooltipContent>
      </Tooltip>
    )
  }
  if (!it.author) return null
  return (
    <span className="inline-flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground" title={it.author}>
      <Avatar name={it.author} />
      <span className="truncate">{it.author}</span>
    </span>
  )
}

function ItemRef({ item: it }: { item: WorkItem }) {
  return <SubjectRef pr={it.number} />
}

function Title({ item: it }: { item: WorkItem }) {
  const url = httpUrl(it.url)
  const cls = "min-w-0 truncate font-medium text-foreground outline-none hover:underline decoration-faint underline-offset-2"
  return url ? (
    <a href={url} target="_blank" rel="noreferrer noopener" className={cls} title={it.title} onClick={(e) => e.stopPropagation()}>
      {it.title}
    </a>
  ) : (
    <span className={cls} title={it.title}>
      {it.title}
    </span>
  )
}

/** Why the item is in its stage. In the desktop row (`besideJob`) a reason that names the lead
 * job is left to the job cell next to it, which says the same with more detail. */
function Reason({ item: it, besideJob }: { item: WorkItem; besideJob?: boolean }) {
  const lead = leadJob(it)
  if (besideJob && lead && isActive(lead.state)) return null
  if (it.stage === "released" && it.released_in)
    return (
      <span className="inline-flex h-5 shrink-0 items-center gap-1 rounded-[5px] border border-border px-1.5 font-mono text-2xs text-muted-foreground" data-released={it.released_in}>
        <TagIcon className="size-3" />
        {it.released_in}
      </span>
    )
  // Shrinks before the title does.
  return it.reason ? <span className="min-w-0 shrink-[1000] truncate text-xs text-muted-foreground">{it.reason}</span> : null
}

const COLS = "grid-cols-[20px_48px_minmax(0,1fr)_minmax(0,176px)_64px_80px_minmax(0,200px)_minmax(0,112px)_36px]"

/** A row: one line of cells on a wide screen, three short lines on a phone. */
function Row({ item: it, now, phone }: { item: WorkItem; now: number; phone: boolean }) {
  const age = <span className="shrink-0 text-xs text-muted-foreground tabular">{formatAge(it.updated_at, now)}</span>
  if (phone) {
    const lead = leadJob(it)
    return (
      <div role="row" data-work-item={it.key} data-stage={it.stage} className="border-b border-border/60 px-4 py-2 text-sm hover:bg-hover">
        <div className="flex min-w-0 items-center gap-2">
          <StageIcon stage={it.stage} />
          <Title item={it} />
          <span className="ml-auto">{age}</span>
        </div>
        <div className="mt-1 flex min-w-0 items-center gap-2 pl-[22px]">
          <ItemRef item={it} />
          <span className="min-w-0 truncate font-mono text-2xs text-muted-foreground">{it.branch}</span>
          <span className="ml-auto flex shrink-0 items-center gap-2">
            {it.checks && it.checks.state !== "none" && <ChecksCell checks={it.checks} />}
            {it.review && <ReviewBadge item={it} />}
            {lead && <StatusIcon state={lead.state} size={12} />}
          </span>
        </div>
        {(it.reason || it.released_in || it.agent) && (
          <div className="mt-0.5 flex min-w-0 items-center gap-2 pl-[22px]">
            <Reason item={it} />
            <span className="ml-auto shrink-0">
              <Who item={it} />
            </span>
          </div>
        )}
      </div>
    )
  }
  return (
    <div role="row" data-work-item={it.key} data-stage={it.stage} className={cn("grid h-10 items-center gap-x-3 border-b border-border/60 pr-4 pl-5 text-sm hover:bg-hover", COLS)}>
      <span role="cell" className="flex">
        <StageIcon stage={it.stage} />
      </span>
      <span role="cell" className="flex">
        <ItemRef item={it} />
      </span>
      <span role="cell" className="flex min-w-0 items-baseline gap-2.5">
        <Title item={it} />
        {(it.labels ?? []).slice(0, 2).map((l) => (
          <span key={l} className="inline-flex h-5 max-w-32 shrink-0 items-center truncate rounded-[5px] border border-border px-1.5 text-2xs text-muted-foreground">
            {l}
          </span>
        ))}
        <Reason item={it} besideJob />
      </span>
      <span role="cell" className="flex min-w-0 items-center gap-1 text-muted-foreground">
        <GitBranchIcon className="size-3 shrink-0 text-faint" />
        <span className="truncate font-mono text-2xs" title={it.branch}>
          {it.branch}
        </span>
      </span>
      <span role="cell" className="flex">
        <ChecksCell checks={it.checks} />
      </span>
      <span role="cell" className="flex">
        <ReviewBadge item={it} />
      </span>
      <span role="cell" className="flex min-w-0">
        <JobCell item={it} now={now} />
      </span>
      <span role="cell" className="flex min-w-0">
        <Who item={it} />
      </span>
      <span role="cell" className="flex justify-end">
        <Tooltip>
          <TooltipTrigger asChild>{age}</TooltipTrigger>
          <TooltipContent side="left">Updated {formatDateTime(it.updated_at)}</TooltipContent>
        </Tooltip>
      </span>
    </div>
  )
}

/** A stage's header; a button that folds the stage when onToggle is given (not while a filter
 * picks what is shown). */
function StageHeader({ stage, count, open, onToggle }: { stage: Stage; count: number; open: boolean; onToggle?: () => void }) {
  const body = (
    <>
      {onToggle && <ChevronDownIcon className={cn("-ml-1 size-3.5 shrink-0 text-faint transition-transform", !open && "-rotate-90")} />}
      <StageIcon stage={stage} />
      <span className="text-xs font-medium text-foreground">{STAGE_LABEL[stage] ?? stage}</span>
      <span className="text-xs text-muted-foreground tabular">{count}</span>
      <span className="ml-auto hidden truncate text-2xs text-faint sm:block">{STAGE_NOTE[stage]}</span>
    </>
  )
  const cls = "sticky top-0 z-10 flex h-8 w-full items-center gap-2 border-b border-border/60 bg-subtle/95 pr-4 pl-4 text-left backdrop-blur-sm md:pl-5"
  return (
    <div role="row">
      {onToggle ? (
        <button type="button" onClick={onToggle} aria-expanded={open} className={cn(cls, "outline-none hover:bg-hover focus-visible:bg-hover")} data-stage-toggle={stage}>
          {body}
        </button>
      ) : (
        <div className={cls}>{body}</div>
      )}
    </div>
  )
}

// A stage shows this many items, then a row that shows more.
const STAGE_PAGE = 20
// Stages folded until the viewer opens them: released work only grows.
const FOLDED_BY_DEFAULT = new Set<Stage>(["released"])
const FOLD_KEY = "pitlane-work-folded"

function readFolds(): Record<string, boolean> {
  try {
    return JSON.parse(localStorage.getItem(FOLD_KEY) ?? "{}") as Record<string, boolean>
  } catch {
    return {}
  }
}

/** A stage's items: folded by default for released work (the viewer's choice is remembered),
 * opened while a filter or search picks the items, and shown STAGE_PAGE at a time. */
function StageGroup({ stage, items, total, onMore, filtered, now, phone }: { stage: Stage; items: WorkItem[]; total: number; onMore: (n: number) => void; filtered: boolean; now: number; phone: boolean }) {
  const [folded, setFolded] = React.useState(() => readFolds()[stage] ?? FOLDED_BY_DEFAULT.has(stage))
  const [limit, setLimit] = React.useState(STAGE_PAGE)
  const open = filtered || !folded
  const toggle = () => {
    const next = !folded
    setFolded(next)
    try {
      localStorage.setItem(FOLD_KEY, JSON.stringify({ ...readFolds(), [stage]: next }))
    } catch {
      /* remembered for this page only */
    }
  }
  const left = total - Math.min(limit, items.length)
  return (
    <div role="rowgroup" data-stage-group={stage} data-open={open || undefined}>
      <StageHeader stage={stage} count={total} open={open} onToggle={filtered ? undefined : toggle} />
      {open && items.slice(0, limit).map((it) => <Row key={it.key} item={it} now={now} phone={phone} />)}
      {open && left > 0 && (
        <div role="row" className="border-b border-border/60">
          <button
            type="button"
            onClick={() => {
              setLimit(limit + STAGE_PAGE)
              onMore(limit + STAGE_PAGE)
            }}
            className="flex h-9 w-full items-center gap-2 pr-4 pl-4 text-left text-xs text-muted-foreground outline-none hover:bg-hover hover:text-foreground focus-visible:bg-hover md:pl-5"
            data-show-more={stage}
          >
            Show {Math.min(STAGE_PAGE, left)} more
            <span className="text-faint tabular">· {left} not shown</span>
          </button>
        </div>
      )}
    </div>
  )
}

// ---- next release ----

function ChangeLine({ c }: { c: Change }) {
  const url = httpUrl(c.url)
  const ref = c.number ? `#${c.number}` : shortSha(c.sha ?? "")
  return (
    <li className="flex min-w-0 items-baseline gap-2 py-0.5 text-xs">
      {url ? (
        <a href={url} target="_blank" rel="noreferrer noopener" className="shrink-0 font-mono text-muted-foreground hover:text-foreground">
          {ref}
        </a>
      ) : (
        <span className="shrink-0 font-mono text-muted-foreground">{ref}</span>
      )}
      <span className="min-w-0 truncate text-foreground/90" title={c.title}>
        {c.title}
      </span>
      {c.breaking && <span className="shrink-0 rounded-[4px] border border-st-failed/40 px-1 text-2xs text-st-failed">breaking</span>}
    </li>
  )
}

function ReleaseBar({ r }: { r: NextRelease }) {
  const [open, setOpen] = React.useState(false)
  const groups = [
    { key: "feat", label: "feat", items: r.waiting.feat ?? [] },
    { key: "fix", label: "fix", items: r.waiting.fix ?? [] },
    { key: "other", label: "other", items: r.waiting.other ?? [] },
  ]
  const waiting = groups.reduce((n, g) => n + g.items.length, 0)
  const pr = r.release_pr
  const prUrl = httpUrl(pr?.url)
  const latest = (r.released ?? [])[0]
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="border-b" data-release-bar>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-2.5 md:px-5">
        <span className="flex items-center gap-2 text-xs text-muted-foreground">
          <TagIcon className="size-3.5" />
          Next release
        </span>
        <span className="flex items-center gap-1.5 font-mono text-sm" data-versions>
          <span className="text-muted-foreground">{r.latest_tag || "none yet"}</span>
          <span className="text-faint">→</span>
          <span className={cn("font-medium", r.next ? "text-foreground" : "text-muted-foreground")} data-next>
            {r.next ? `${r.next_at_least ? "≥ " : ""}${r.next}` : r.next_note || "?"}
          </span>
        </span>
        <span className="rounded-[5px] border border-border px-1.5 py-px text-2xs text-muted-foreground">{r.convention}</span>
        <CollapsibleTrigger asChild>
          <button type="button" className="flex items-center gap-2 rounded-md px-1.5 py-0.5 text-xs hover:bg-hover disabled:opacity-60" disabled={!waiting} aria-label="Changes waiting">
            {groups.map((g) => (
              <span key={g.key} className="tabular" data-group={g.key}>
                <span className={g.items.length ? "font-medium text-foreground" : "text-faint"}>{g.items.length}</span> <span className="text-muted-foreground">{g.label}</span>
              </span>
            ))}
            {r.capped && <span className="text-faint">+ more</span>}
            {waiting > 0 && <ChevronDownIcon className={cn("size-3.5 text-muted-foreground transition-transform", open && "rotate-180")} />}
          </button>
        </CollapsibleTrigger>
        <span className="ml-auto flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 text-xs">
          {pr && (
            <a href={prUrl} target="_blank" rel="noreferrer noopener" className="flex min-w-0 items-center gap-1.5 text-muted-foreground hover:text-foreground" data-release-pr={pr.number}>
              <GitPullRequestIcon className="size-3.5 shrink-0" />
              <span className="font-mono">#{pr.number}</span>
              <span className="max-w-56 truncate text-foreground/90">{pr.title}</span>
              {pr.checks && pr.checks !== "none" && <StatusIcon state={checksIcon(pr.checks)} size={12} />}
            </a>
          )}
          {latest && (
            <Tooltip>
              <TooltipTrigger asChild>
                <span className="flex items-center gap-1.5 text-muted-foreground" data-released-marker={latest.tag}>
                  <StatusIcon state="passed" size={12} />
                  <span className="font-mono text-foreground/85">{latest.tag}</span>
                  released · {plural((latest.prs ?? []).length, "PR")}
                </span>
              </TooltipTrigger>
              <TooltipContent side="bottom" className="max-w-80 flex-col items-start gap-0.5">
                {(r.released ?? []).map((g) => (
                  <span key={g.tag}>
                    <span className="font-mono">{g.tag}</span> <span className="text-muted-foreground">{(g.prs ?? []).map((p) => `#${p.number}`).join(" ")}</span>
                  </span>
                ))}
              </TooltipContent>
            </Tooltip>
          )}
        </span>
      </div>
      <CollapsibleContent>
        <div className="grid gap-4 border-t border-border/60 bg-subtle/40 px-4 py-3 md:grid-cols-3 md:px-5">
          {groups.map((g) => (
            <div key={g.key} className="min-w-0">
              <div className="mb-1 text-2xs font-medium text-muted-foreground uppercase">
                {g.label} <span className="tabular">{g.items.length}</span>
              </div>
              {g.items.length ? (
                <ul>
                  {g.items.map((c) => (
                    <ChangeLine key={(c.number ? `pr${c.number}` : c.sha) ?? c.title} c={c} />
                  ))}
                </ul>
              ) : (
                <p className="text-xs text-faint">None</p>
              )}
            </div>
          ))}
        </div>
      </CollapsibleContent>
    </Collapsible>
  )
}

// ---- setup notices ----

const code = "rounded-[4px] bg-muted px-1 font-mono text-[0.92em]"

function VCSSetup({ project }: { project: string }) {
  return (
    <div className="mx-auto w-full max-w-lg space-y-2 text-left text-sm text-muted-foreground">
      <p>
        Add <code className={code}>vcs</code> to the project to see its pull requests by stage, with their checks, reviews and the next release:
      </p>
      <pre tabIndex={0} role="region" aria-label="Project YAML" className={cn("overflow-x-auto rounded-md border bg-subtle px-3 py-2 font-mono text-xs text-foreground", scrollBox)}>{`vcs:
  provider: github
  repo: example-org/${project}
  default_branch: main
  release:
    convention: release-please   # or conventional-commits, tags
    tag_pattern: "v*"`}</pre>
      <p>
        and point <code className={code}>github_token_file</code> in serve.yaml at a file holding a read-only fine-grained token. Until then, this page lists the branches Pitlane has run jobs for.
      </p>
      <p>
        <Link to="/projects/$name" params={{ name: project }} className="text-foreground underline decoration-faint underline-offset-2">
          Edit {project}
        </Link>
      </p>
    </div>
  )
}

function StatusNotice({ status, project }: { status: VCSStatus; project: string }) {
  if (!status.configured)
    return (
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 border-b px-4 py-2 text-xs text-muted-foreground md:px-5" data-vcs-notice="unconfigured">
        <FolderGit2Icon className="size-3.5 text-faint" />
        <span>
          {project} has no <code className={code}>vcs</code>: branches from Pitlane&apos;s jobs only.
        </span>
        <Link to="/projects/$name" params={{ name: project }} className="text-foreground underline decoration-faint underline-offset-2">
          Connect a repository
        </Link>
      </div>
    )
  if (status.connected)
    return status.truncated ? (
      <div className="flex items-center gap-2 border-b px-4 py-2 text-xs text-muted-foreground md:px-5" data-vcs-notice="truncated">
        <TriangleAlertIcon className="size-3.5 text-faint" />
        More open or recently closed pull requests than the sync reads: the most recently updated are shown.
      </div>
    ) : null
  return (
    <div role="status" className="flex flex-wrap items-center gap-x-2 gap-y-1 border-b px-4 py-2 text-xs md:px-5" data-vcs-notice="disconnected">
      <TriangleAlertIcon className="size-3.5 text-st-lost" />
      <span className="font-medium text-foreground">GitHub not connected</span>
      <span className="text-muted-foreground">{status.detail}</span>
      <span className="text-muted-foreground">· {status.next ? `${status.next}. ` : ""}Until then, Pitlane&apos;s own jobs only.</span>
    </div>
  )
}

function SyncState({ status, now }: { status: VCSStatus; now: number }) {
  if (!status.configured) return null
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground" data-sync={status.connected ? "connected" : "disconnected"}>
          <span className={cn("size-1.5 shrink-0 rounded-full", status.connected ? "bg-st-passed" : "bg-st-lost")} />
          <span className="truncate font-mono text-2xs">{status.repo}</span>
          {status.synced_at && <span className="hidden tabular sm:inline">· {formatAgo(status.synced_at, now)}</span>}
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 flex-col items-start gap-0.5">
        <span>{status.connected ? `Synced with ${status.repo}` : `Not connected: ${status.detail}`}</span>
        {status.synced_at && <span className="text-muted-foreground">Last sync {formatDateTime(status.synced_at)}</span>}
        {status.rate_limited_until && <span className="text-muted-foreground">Rate limited until {formatDateTime(status.rate_limited_until)}</span>}
        {status.statuses_only && <span className="text-muted-foreground">Commit statuses only: the token cannot read check runs</span>}
        {status.truncated && <span className="text-muted-foreground">More pull requests than the sync reads: the most recently updated are shown</span>}
      </TooltipContent>
    </Tooltip>
  )
}

// ---- approvals lane ----

/** The project's approvals waiting for a decision, above the stages: what needs a person first. */
function ApprovalsLane({ project, now }: { project: string; now: number }) {
  const pending = useQuery(q.approvals())
  const items = (pending.data ?? []).filter((a) => a.project === project)
  if (items.length === 0) return null
  return (
    <section aria-label="Approvals" className="border-b" data-approvals-lane>
      <div className="flex h-8 items-center gap-2 border-b border-border/60 bg-subtle/95 pr-4 pl-4 md:pl-5">
        <span className="size-1.5 rounded-full bg-st-lost" />
        <span className="text-xs font-medium text-foreground">Needs approval</span>
        <span className="text-xs text-muted-foreground tabular">{items.length}</span>
        <Link to="/approvals" search={{ project }} className="ml-auto text-2xs text-muted-foreground hover:text-foreground">
          Review all
        </Link>
      </div>
      {items.map((a) => (
        <ApprovalRow key={a.subject} a={a} now={now} />
      ))}
    </section>
  )
}

// ---- page ----

export function WorkPage() {
  const search = useSearch({ from: "/app/work" })
  const navigate = useNavigate({ from: "/work" })
  const set = (patch: Partial<WorkSearch>) => navigate({ search: (s) => ({ ...s, ...patch }), replace: true })
  const now = useNow(5_000)
  const { session } = useSession()
  const projects = useQuery(q.projects())
  const visibleProjects = (projects.data ?? []).filter((p) => canSeeWork(p, session.scopes))
  // The newest items of each stage; all of them once something is searched for or picked by
  // author, which happens here in the page.
  const [limit, setLimit] = React.useState(STAGE_PAGE)
  const [allAuthors, setAllAuthors] = React.useState(false)
  const picked = !!(search.who || search.q)
  const work = useQuery({
    ...q.work(search.project, picked || allAuthors ? undefined : limit),
    // More of the same project: what is shown stays until the rest is there.
    placeholderData: (old, query) => (query?.queryKey[1] === (search.project ?? "") ? old : undefined),
  })
  const project = work.data?.project ?? search.project
  const status = work.data?.status
  const release = useQuery({ ...q.release(project ?? ""), enabled: !!project && !!status?.configured })
  const inputRef = React.useRef<HTMLInputElement>(null)
  const [text, setText] = React.useState(search.q ?? "")
  React.useEffect(() => setText(search.q ?? ""), [search.q])
  useHotkeys([{ keys: "/", handler: () => inputRef.current?.focus() }])

  const phone = useIsMobile()

  // Recomputed when the data or the filters change, not on every tick of the clock.
  const { stages, people, agents, counts, visible, total } = React.useMemo(() => {
    const stages = work.data?.stages ?? []
    const all = stages.flatMap((s) => s.items ?? [])
    const shown = (it: WorkItem) => (!search.who || who(it) === search.who) && (!search.q || textMatch(it, search.q))
    const matching = stages.map((s) => {
      const items = (s.items ?? []).filter(shown)
      return { stage: s.stage, items, total: search.who || search.q ? items.length : s.total }
    })
    return {
      stages: stages.map((s) => s.stage),
      people: [...new Set(all.map(who).filter(Boolean))].sort((a, b) => a.localeCompare(b)),
      agents: new Set(all.map((it) => it.agent?.agent || it.agent?.session).filter(Boolean)),
      counts: Object.fromEntries(matching.map((s) => [s.stage, s.total])),
      visible: matching.filter((s) => (!search.stage || s.stage === search.stage) && s.items.length > 0),
      total: matching.reduce((n, s) => n + s.total, 0),
    }
  }, [work.data, search.who, search.q, search.stage])
  const filtered = !!(search.who || search.q || search.stage)

  return (
    <Page crumbs={[{ label: "Work" }]}>
      <div className="flex min-h-full flex-col">
        <div className="flex flex-col gap-2 border-b px-4 py-2.5 md:px-5 lg:flex-row lg:items-center lg:gap-4">
          <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
            {visibleProjects.length > 1 && (
              <FilterChip icon={FolderGit2Icon} label="Project" value={project} onClear={() => set({ project: undefined })}>
                <DropdownMenuRadioGroup value={project ?? ""} onValueChange={(v) => set({ project: v || undefined, who: undefined })}>
                  {visibleProjects.map((p) => (
                    <DropdownMenuRadioItem key={p.name} value={p.name}>
                      {p.name}
                      {p.spec.vcs && <span className="ml-auto font-mono text-2xs text-muted-foreground">{p.spec.vcs.repo}</span>}
                    </DropdownMenuRadioItem>
                  ))}
                </DropdownMenuRadioGroup>
              </FilterChip>
            )}
            <FilterChip icon={UserIcon} label="Author" value={search.who} onOpen={() => setAllAuthors(true)} onClear={() => set({ who: undefined })}>
              <DropdownMenuRadioGroup value={search.who ?? ""} onValueChange={(v) => set({ who: v || undefined })}>
                <DropdownMenuRadioItem value="">Everyone</DropdownMenuRadioItem>
                <DropdownMenuSeparator />
                {people.map((p) => (
                  <DropdownMenuRadioItem key={p} value={p}>
                    {agents.has(p) ? <BotIcon /> : <Avatar name={p} />}
                    {p}
                  </DropdownMenuRadioItem>
                ))}
              </DropdownMenuRadioGroup>
            </FilterChip>
            <div className="relative flex h-7 w-full items-center sm:w-64">
              <SearchIcon className="pointer-events-none absolute left-2 size-3.5 text-muted-foreground" />
              <input
                ref={inputRef}
                value={text}
                onChange={(e) => {
                  setText(e.target.value)
                  set({ q: e.target.value || undefined })
                }}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    setText("")
                    set({ q: undefined })
                    e.currentTarget.blur()
                  }
                }}
                aria-label="Filter work"
                placeholder="Filter by title, branch, #…"
                className="h-full w-full rounded-md border border-transparent bg-transparent pr-7 pl-7 text-xs outline-none placeholder:text-muted-foreground hover:bg-hover focus:border-border focus:bg-background"
              />
              {!text && <Kbd className="absolute right-1.5">/</Kbd>}
            </div>
          </div>
          {status && <SyncState status={status} now={now} />}
        </div>

        {work.data && (
          <div role="tablist" aria-label="Stages" className="flex items-center gap-1 overflow-x-auto border-b px-3 py-1.5 md:px-4" data-scroll-x>
            <button type="button" role="tab" aria-selected={!search.stage} onClick={() => set({ stage: undefined })} className={cn("flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-xs", !search.stage ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:bg-hover")}>
              All <span className="tabular text-muted-foreground">{total}</span>
            </button>
            {stages.map((st) => (
              <button
                key={st}
                type="button"
                role="tab"
                aria-selected={search.stage === st}
                data-stage-tab={st}
                onClick={() => set({ stage: search.stage === st ? undefined : st })}
                className={cn("flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-xs", search.stage === st ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:bg-hover")}
              >
                <StageIcon stage={st} />
                {STAGE_LABEL[st]}
                <span className={cn("tabular", counts[st] ? "text-muted-foreground" : "text-faint")}>{counts[st] ?? 0}</span>
              </button>
            ))}
          </div>
        )}

        {project && <ApprovalsLane project={project} now={now} />}
        {status && project && <StatusNotice status={status} project={project} />}
        {release.data && <ReleaseBar r={release.data} />}

        <div role="table" aria-label="Work" className="flex-1">
          {isForbidden(work.error) ? (
            <div className="p-4">
              <EmptyState icon={EyeOffIcon} title="Work is not shown to this login">
                <p className="max-w-md text-sm text-muted-foreground" data-work-hidden>
                  {work.error.message}. {work.error.next && <>Next: {work.error.next}.</>}
                </p>
              </EmptyState>
            </div>
          ) : work.isError ? (
            <div className="p-4">
              <LoadError error={work.error} what="work" />
            </div>
          ) : work.isPending ? (
            <div className="space-y-px p-4">
              {Array.from({ length: 8 }, (_, i) => (
                <Skeleton key={i} className="h-9 w-full" />
              ))}
            </div>
          ) : visible.length === 0 && filtered ? (
            <div className="p-4">
              <EmptyState icon={GitPullRequestIcon} title="Nothing matches these filters">
                <Button variant="outline" size="sm" onClick={() => navigate({ search: { project: search.project }, replace: true })}>
                  Clear filters
                </Button>
              </EmptyState>
            </div>
          ) : visible.length === 0 ? (
            <div className="p-4">
              <EmptyState icon={GitPullRequestIcon} title={status?.configured ? "No open pull requests or recent branches" : `${project ?? "This project"} is not connected to a repository`}>
                {status?.configured ? (
                  <p className="max-w-md text-sm text-muted-foreground">
                    Pull requests of <span className="font-mono text-xs">{status.repo}</span> appear here as the server syncs them, and so do branches Pitlane runs jobs for.
                  </p>
                ) : (
                  project && <VCSSetup project={project} />
                )}
              </EmptyState>
            </div>
          ) : (
            visible.map((s) => <StageGroup key={s.stage} stage={s.stage} items={s.items} total={s.total} onMore={(n) => setLimit((l) => Math.max(l, n))} filtered={filtered} now={now} phone={phone} />)
          )}
        </div>
      </div>
    </Page>
  )
}
