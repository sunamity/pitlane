import * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useInfiniteQuery, useQuery } from "@tanstack/react-query"
import { CircleDashedIcon, FolderGit2Icon, GroupIcon, HistoryIcon, HourglassIcon, SearchIcon, ServerIcon, TagIcon, XIcon } from "lucide-react"
import { useAppActions } from "@/components/app-actions"
import { AGENT_DETAIL_LABELS, Avatar, Labels, LiveDot } from "@/components/bits"
import { JobName, ScopeName } from "@/components/job-name"
import { JobRowMenu } from "@/components/job-row-menu"
import { LoadError } from "@/components/load-error"
import { LoadMore } from "@/components/load-more"
import { Page } from "@/components/shell"
import { FinishedSparkline } from "@/components/sparkline"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useIsMobile } from "@/hooks/use-mobile"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { FINAL_STATES, isActive, JOB_STATES, type Job, type JobState } from "@/lib/api/types"
import { formatAge, formatDateTime, formatDuration, formatUntil, matchesWords } from "@/lib/format"
import { countText } from "@/lib/issues"
import { useHotkeys } from "@/lib/hotkeys"
import { usePages } from "@/lib/pages"
import { byPredictedStart, waitText } from "@/lib/queue"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

export interface QueueSearch {
  state?: string
  project?: string
  label?: string
  q?: string
  /** Group the jobs by a label key, or by the job's branch or repo. */
  group?: string
}

/** The value a job is grouped by: branch and repo are job fields (the branch label as a fallback). */
function groupValue(j: Job, key: string): string | undefined {
  if (key === "branch") return j.branch || j.labels?.branch || undefined
  if (key === "repo") return j.repo || undefined
  return j.labels?.[key] || undefined
}

const GROUPS = ["branch", "pr", "session", "agent", "repo"]

function parseLabel(l?: string): Record<string, string> | undefined {
  if (!l) return undefined
  const i = l.indexOf("=")
  return i > 0 ? { [l.slice(0, i)]: l.slice(i + 1) } : undefined
}

function textMatch(j: Job, s: string) {
  return matchesWords([j.id, j.title ?? "", j.project, j.scope, j.spec.command, j.machine ?? "", j.submitted_by, ...Object.entries(j.labels ?? {}).flat()].join(" "), s)
}

// ---- filter bar ----

export function FilterChip({ icon: Icon, label, value, children, onClear, onOpen }: { icon: typeof TagIcon; label: string; value?: string; children: React.ReactNode; onClear: () => void; onOpen?: () => void }) {
  return (
    <div className={cn("flex h-7 items-center rounded-md border text-xs transition-colors", value ? "border-border bg-subtle" : "border-dashed border-border")}>
      <DropdownMenu onOpenChange={(o) => o && onOpen?.()}>
        <DropdownMenuTrigger asChild>
          <button type="button" className={cn("flex h-full items-center gap-1.5 rounded-md px-2 outline-none hover:bg-hover focus-visible:ring-2 focus-visible:ring-ring", value && "rounded-r-none pr-1.5")}>
            <Icon className="size-3.5 text-muted-foreground" />
            <span className={cn(value ? "text-muted-foreground" : "text-foreground/80")}>{label}</span>
            {value && <span className="max-w-40 truncate font-medium text-foreground">{value}</span>}
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="start" className="w-56">
          {children}
        </DropdownMenuContent>
      </DropdownMenu>
      {value && (
        <button type="button" onClick={onClear} className="flex h-full items-center rounded-r-md border-l px-1 text-muted-foreground hover:bg-hover hover:text-foreground" aria-label={`Clear ${label}`}>
          <XIcon className="size-3" />
        </button>
      )}
    </div>
  )
}

function FilterBar({ jobs, projects, search, counts }: { jobs: Job[]; projects: string[]; search: QueueSearch; counts: Record<string, number> }) {
  const navigate = useNavigate({ from: "/" })
  const set = (patch: Partial<QueueSearch>) => navigate({ search: (s) => ({ ...s, ...patch }), replace: true })
  const inputRef = React.useRef<HTMLInputElement>(null)
  const [text, setText] = React.useState(search.q ?? "")
  React.useEffect(() => setText(search.q ?? ""), [search.q])

  useHotkeys([{ keys: "/", handler: () => inputRef.current?.focus() }])

  const labelKeys = new Map<string, Set<string>>()
  for (const j of jobs) for (const [k, v] of Object.entries(j.labels ?? {})) (labelKeys.get(k) ?? labelKeys.set(k, new Set()).get(k)!).add(v)

  return (
    <div className="flex flex-wrap items-center gap-1.5">
      <FilterChip icon={CircleDashedIcon} label="State" value={search.state ? (search.state === "active" ? "Active" : stateLabel(search.state as JobState)) : undefined} onClear={() => set({ state: undefined })}>
        <DropdownMenuRadioGroup value={search.state ?? ""} onValueChange={(v) => set({ state: v || undefined })}>
          <DropdownMenuRadioItem value="">All states</DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="active">
            Active <span className="ml-auto text-2xs text-muted-foreground tabular">{(counts.queued ?? 0) + (counts.running ?? 0)}</span>
          </DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          {JOB_STATES.map((s) => (
            <DropdownMenuRadioItem key={s} value={s}>
              <StatusIcon state={s} />
              {stateLabel(s)}
              <span className="ml-auto text-2xs text-muted-foreground tabular">{counts[s] ?? 0}</span>
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </FilterChip>
      <FilterChip icon={FolderGit2Icon} label="Project" value={search.project} onClear={() => set({ project: undefined })}>
        <DropdownMenuRadioGroup value={search.project ?? ""} onValueChange={(v) => set({ project: v || undefined })}>
          <DropdownMenuRadioItem value="">All projects</DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          {projects.map((p) => (
            <DropdownMenuRadioItem key={p} value={p}>
              {p}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </FilterChip>
      <FilterChip icon={TagIcon} label="Label" value={search.label} onClear={() => set({ label: undefined })}>
        <div className="max-h-80 overflow-y-auto">
          <DropdownMenuRadioGroup value={search.label ?? ""} onValueChange={(v) => set({ label: v || undefined })}>
            {[...labelKeys.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([k, vs]) => (
              <React.Fragment key={k}>
                <DropdownMenuLabel className="text-2xs font-medium text-muted-foreground">{k}</DropdownMenuLabel>
                {[...vs].sort().map((v) => (
                  <DropdownMenuRadioItem key={v} value={`${k}=${v}`} className="text-xs">
                    <span className="truncate">{v}</span>
                  </DropdownMenuRadioItem>
                ))}
              </React.Fragment>
            ))}
          </DropdownMenuRadioGroup>
        </div>
      </FilterChip>
      <FilterChip icon={GroupIcon} label="Group" value={search.group} onClear={() => set({ group: undefined })}>
        <DropdownMenuRadioGroup value={search.group ?? ""} onValueChange={(v) => set({ group: v || undefined })}>
          <DropdownMenuRadioItem value="">No grouping</DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          {[...new Set([...GROUPS, ...[...labelKeys.keys()].sort()])].map((k) => (
            <DropdownMenuRadioItem key={k} value={k}>
              {k}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </FilterChip>
      <div className="relative flex h-7 min-w-0 basis-full items-center sm:ml-1 sm:max-w-64 sm:basis-auto sm:flex-1">
        <SearchIcon className="pointer-events-none absolute left-2 size-3.5 text-muted-foreground" />
        <input
          ref={inputRef}
          data-filter-input
          value={text}
          onChange={(e) => {
            setText(e.target.value)
            set({ q: e.target.value || undefined })
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape") {
              if (text) {
                setText("")
                set({ q: undefined })
              }
              e.currentTarget.blur()
            }
          }}
          placeholder="Filter by title, id, label…"
          className="h-full w-full rounded-md border border-transparent bg-transparent pr-7 pl-7 text-xs outline-none placeholder:text-muted-foreground hover:bg-hover focus:border-border focus:bg-background"
        />
        {!text && <Kbd className="absolute right-1.5">/</Kbd>}
      </div>
    </div>
  )
}

// ---- table ----

type Section = { key: string; title: string; icon: React.ReactNode; jobs: Job[]; note?: string; mono?: boolean; /** More of them are not loaded. */ more?: boolean }

const COLS = "grid-cols-[28px_minmax(0,1fr)_auto] md:grid-cols-[28px_72px_minmax(0,1fr)_minmax(0,212px)_172px_64px_56px_44px]"

function ReasonCell({ job: j, now }: { job: Job; now: number }) {
  const { reason, prediction } = waitText(j, now)
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
          <HourglassIcon className="size-3 shrink-0 text-faint" />
          <span className="truncate">{reason}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 flex-col items-start gap-0.5 text-pretty">
        <span>{reason}</span>
        {prediction && <span className="text-muted-foreground">Predicted: {prediction}</span>}
        {j.estimated_start && <span className="text-muted-foreground tabular">{formatDateTime(j.estimated_start)}</span>}
      </TooltipContent>
    </Tooltip>
  )
}

function Row({ job: j, selected, now, position }: { job: Job; selected: boolean; now: number; position?: number }) {
  const navigate = useNavigate()
  // Run time: live while running, final once finished; a queued job has none yet.
  const elapsed =
    j.state === "running" && j.started_at
      ? now - Date.parse(j.started_at)
      : j.started_at && j.finished_at
        ? Date.parse(j.finished_at) - Date.parse(j.started_at)
        : undefined
  // When: submitted for active jobs (how long it has been in the system), finished otherwise.
  const when = j.finished_at ?? j.created_at
  const wait = j.state === "queued" ? waitText(j, now) : undefined
  return (
    <div
      role="row"
      data-job-id={j.id}
      aria-selected={selected}
      onClick={() => navigate({ to: "/jobs/$id", params: { id: j.id } })}
      className={cn(
        "group/row relative grid h-10 cursor-default items-center gap-x-3 border-b border-border/60 pr-2 pl-4 text-sm md:h-9 md:pl-5",
        COLS,
        selected ? "bg-accent" : "hover:bg-hover",
      )}
    >
      {selected && <span className="absolute inset-y-0 left-0 w-0.5 bg-brand" aria-hidden />}
      <span className="flex items-center" role="cell">
        <StatusIcon state={j.state} />
      </span>
      <span role="cell" className="hidden font-mono text-xs text-faint md:block">
        {j.id.slice(0, 8)}
      </span>
      <span role="cell" className="flex min-w-0 flex-col md:flex-row md:items-baseline md:gap-2.5">
        {/* Desktop: the title leads; project/scope and the command follow, muted. No title: project/scope leads. */}
        <span className="flex min-w-0 items-baseline gap-2.5">
          <Link
            to="/jobs/$id"
            params={{ id: j.id }}
            className="min-w-0 truncate font-medium text-foreground outline-none"
            onClick={(e) => e.stopPropagation()}
            tabIndex={-1}
            title={j.title}
          >
            <JobName job={j} />
          </Link>
          {position !== undefined && <span className="shrink-0 text-2xs text-faint tabular md:hidden">#{position}</span>}
        </span>
        {j.title && (
          <span className="hidden shrink-0 text-xs text-muted-foreground md:inline">
            <ScopeName job={j} />
          </span>
        )}
        <span className="hidden min-w-0 flex-[1_1000_0%] truncate font-mono text-xs text-faint md:inline" title={j.spec.command}>
          {j.spec.command}
        </span>
        <span className="truncate text-xs text-muted-foreground md:hidden">
          {j.title && (
            <>
              <ScopeName job={j} />
              <span className="px-1 text-faint">·</span>
            </>
          )}
          {wait
            ? [wait.reason, wait.prediction].filter(Boolean).join(" · ")
            : j.labels?.pr
              ? `#${j.labels.pr}`
              : (j.branch || j.labels?.branch || j.labels?.requester || "")}
        </span>
      </span>
      <span role="cell" className="hidden min-w-0 md:flex">
        <Labels labels={j.labels} max={2} skip={["requester", ...AGENT_DETAIL_LABELS]} />
      </span>
      <span role="cell" className="hidden min-w-0 md:flex">
        {j.state === "queued" ? (
          <ReasonCell job={j} now={now} />
        ) : j.cached_from ? (
          <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground" data-cached>
            <span className="rounded-[4px] bg-muted px-1 text-2xs">cached</span>
            <span className="truncate font-mono text-faint">{j.cached_from.slice(0, 8)}</span>
          </span>
        ) : j.machine ? (
          <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
            <ServerIcon className="size-3 shrink-0 text-faint" />
            <span className="truncate">{j.machine}</span>
            {j.attempt > 1 && <span className="rounded-[4px] bg-muted px-1 text-2xs text-muted-foreground">attempt {j.attempt}</span>}
          </span>
        ) : (
          <span className="text-xs text-faint">—</span>
        )}
      </span>
      <span role="cell" className="hidden text-right text-xs text-muted-foreground tabular md:block">
        {elapsed !== undefined ? (
          <span className={cn(j.state === "running" && "text-foreground/90")}>{formatDuration(elapsed)}</span>
        ) : j.state === "queued" && j.estimated_start ? (
          <Tooltip>
            <TooltipTrigger asChild>
              <span className="text-brand/90">{formatUntil(j.estimated_start, now)}</span>
            </TooltipTrigger>
            <TooltipContent side="left">
              Predicted to start {formatDateTime(j.estimated_start)}
              {j.estimated_machine ? ` on ${j.estimated_machine}` : ""}
            </TooltipContent>
          </Tooltip>
        ) : null}
      </span>
      <span role="cell" className="flex items-center justify-end gap-2 text-right text-xs text-muted-foreground tabular">
        <Tooltip>
          <TooltipTrigger asChild>
            <span>
              <span className="md:hidden">{j.state === "running" && elapsed !== undefined ? formatDuration(elapsed) : formatAge(when, now)}</span>
              <span className="hidden md:inline">{formatAge(when, now)}</span>
            </span>
          </TooltipTrigger>
          <TooltipContent side="left" className="flex-col items-start gap-0.5 tabular">
            <span>Submitted {formatDateTime(j.created_at)}</span>
            {j.started_at && <span>Started {formatDateTime(j.started_at)}</span>}
            {j.finished_at && <span>Finished {formatDateTime(j.finished_at)}</span>}
          </TooltipContent>
        </Tooltip>
      </span>
      <span role="cell" className="hidden items-center justify-end gap-1 md:flex">
        <span className="group-hover/row:hidden group-aria-selected/row:hidden">
          <Tooltip>
            <TooltipTrigger asChild>
              <span>
                <Avatar name={j.labels?.requester ?? j.submitted_by} />
              </span>
            </TooltipTrigger>
            <TooltipContent side="left">
              {j.labels?.requester && j.labels.requester !== j.submitted_by ? `${j.labels.requester} via ${j.submitted_by}` : `Submitted by ${j.submitted_by}`}
            </TooltipContent>
          </Tooltip>
        </span>
        <JobRowMenu job={j} className="hidden group-hover/row:inline-flex group-aria-selected/row:inline-flex data-[state=open]:inline-flex" />
      </span>
    </div>
  )
}

function SectionHeader({ s }: { s: Section }) {
  return (
    <div role="row" className="sticky top-0 z-10 flex h-8 items-center gap-2 border-b border-border/60 bg-subtle/95 pr-4 pl-4 backdrop-blur-sm md:pl-5">
      {s.icon}
      <span className={cn("min-w-0 truncate text-xs font-medium text-foreground", s.mono && "font-mono")}>{s.title}</span>
      <span className="text-xs text-muted-foreground tabular">{countText(s.jobs.length, !!s.more)}</span>
      {s.note && <span className="ml-auto hidden truncate text-2xs text-faint sm:block">{s.note}</span>}
    </div>
  )
}

const newestFirst = (a: Job, b: Job) => Date.parse(b.finished_at ?? b.started_at ?? b.created_at) - Date.parse(a.finished_at ?? a.started_at ?? a.created_at)

/**
 * One section per value of the group key, the most recently active group first; each header shows
 * its newest job's state. Jobs without the key come last.
 */
function groupSections(jobs: Job[], key: string): Section[] {
  const groups = new Map<string, Job[]>()
  for (const j of jobs) {
    const v = groupValue(j, key) ?? ""
    ;(groups.get(v) ?? groups.set(v, []).get(v)!).push(j)
  }
  return [...groups.entries()]
    .map(([v, js]) => {
      js.sort((a, b) => Number(isActive(b.state)) - Number(isActive(a.state)) || newestFirst(a, b))
      const latest = js.slice().sort(newestFirst)[0]!
      return {
        key: `group:${v}`,
        title: v || `no ${key}`,
        mono: !!v && key !== "session_title",
        icon: <StatusIcon state={latest.state} />,
        jobs: js,
        note: `${key} · latest ${stateLabel(latest.state).toLowerCase()}`,
        at: Date.parse(latest.finished_at ?? latest.started_at ?? latest.created_at),
      }
    })
    .sort((a, b) => Number(a.key === "group:") - Number(b.key === "group:") || b.at - a.at)
}

// ---- page ----

export function QueuePage() {
  const search = useSearch({ from: "/app/" })
  const navigate = useNavigate()
  const now = useNow()
  const { requestCancel } = useAppActions()
  const { can, canCancel } = useSession()
  const mobile = useIsMobile()
  const labels = parseLabel(search.label)
  const filter = { project: search.project, labels }
  // The server filters by project and label; the text search is local.
  const one = search.state ? (search.state === "active" ? ["queued", "running"] : [search.state]) : undefined
  // Active jobs are read whole: the queue's order and positions need all of them. Finished ones
  // only grow, so they come a page at a time.
  const activeStates = (one ?? ["queued", "running"]).filter(isActive)
  const finalStates = (one ?? [...FINAL_STATES]).filter((s) => !isActive(s))
  const activeQ = useQuery({ ...q.jobs({ ...filter, states: activeStates, limit: 1000 }), enabled: activeStates.length > 0 })
  const finished = usePages(useInfiniteQuery({ ...q.jobPages({ ...filter, states: finalStates }), enabled: finalStates.length > 0 }), (j) => j.id)
  const more = finalStates.length > 0 && finished.more
  const stats = useQuery(q.stats(filter))
  const projects = useQuery(q.projects())
  const pending = (activeStates.length > 0 && activeQ.isPending) || (finalStates.length > 0 && finished.isPending)
  const error = activeQ.error ?? (finished.items.length ? null : finished.error)

  const loaded = React.useMemo(
    () => {
      // A job that just ended can be in both until both are read again.
      const active = activeStates.length > 0 ? (activeQ.data ?? []) : []
      const done = finalStates.length > 0 ? finished.items : []
      const ended = new Set(done.map((j) => j.id))
      return [...active.filter((j) => !ended.has(j.id)), ...done]
    },
    [activeStates.length, finalStates.length, activeQ.data, finished.items],
  )
  const jobs = React.useMemo(() => (search.q ? loaded.filter((j) => textMatch(j, search.q!)) : loaded), [loaded, search.q])

  // Recomputed when the jobs change, not on every tick of the clock.
  const position = React.useMemo(() => new Map(byPredictedStart(loaded.filter((j) => j.state === "queued")).map((j, i) => [j.id, i + 1])), [loaded])
  const sections: Section[] = React.useMemo(() => (
    search.group
      ? groupSections(jobs, search.group)
      : [
          { key: "running", title: "Running", icon: <StatusIcon state="running" />, jobs: jobs.filter((j) => j.state === "running").sort((a, b) => Date.parse(a.started_at!) - Date.parse(b.started_at!)) },
          { key: "queued", title: "Queued", icon: <StatusIcon state="queued" />, jobs: byPredictedStart(jobs.filter((j) => j.state === "queued")), note: "By predicted start · the scheduler's estimate" },
          { key: "recent", title: "Recent", icon: <HistoryIcon className="size-3.5 text-muted-foreground" />, jobs: jobs.filter((j) => !isActive(j.state)).sort(newestFirst), more },
        ]
  ).filter((s) => s.jobs.length > 0), [jobs, search.group, more])

  const flat = sections.flatMap((s) => s.jobs)
  const [selected, setSelected] = React.useState<string | null>(null)
  const selIndex = flat.findIndex((j) => j.id === selected)

  const move = (d: number) => {
    const i = selIndex < 0 ? (d > 0 ? 0 : flat.length - 1) : Math.min(flat.length - 1, Math.max(0, selIndex + d))
    const id = flat[i]?.id
    if (!id) return
    setSelected(id)
    document.querySelector(`[data-job-id="${id}"]`)?.scrollIntoView({ block: "nearest" })
  }
  useHotkeys([
    { keys: "j", handler: () => move(1) },
    { keys: "k", handler: () => move(-1) },
    { keys: "ArrowDown", handler: () => move(1) },
    { keys: "ArrowUp", handler: () => move(-1) },
    { keys: "Enter", handler: () => selected && navigate({ to: "/jobs/$id", params: { id: selected } }) },
    { keys: "Escape", handler: () => setSelected(null) },
    {
      keys: "c",
      handler: () => {
        const j = flat[selIndex]
        if (j && isActive(j.state) && canCancel(j)) requestCancel(j)
      },
    },
  ])

  const counts = stats.data?.counts ?? {}
  const hourlyTotal = (stats.data?.hourly ?? []).reduce((a, h) => a + h.passed + h.failed + h.other, 0)
  const hourlyPassed = (stats.data?.hourly ?? []).reduce((a, h) => a + h.passed, 0)
  const passRate = hourlyTotal ? Math.round((hourlyPassed / hourlyTotal) * 100) : 0
  const filtered = !!(search.state || search.project || search.label || search.q)

  return (
    <Page crumbs={[{ label: "Queue" }]}>
      <div className="flex min-h-full flex-col">
        <div className="flex flex-col gap-2 border-b px-4 py-2.5 md:px-5 lg:flex-row lg:items-center lg:gap-4">
          <div className="min-w-0 flex-1">
            <FilterBar jobs={loaded} projects={(projects.data ?? []).map((p) => p.name).sort()} search={search} counts={counts} />
          </div>
          <div className="flex items-center gap-3 text-xs text-muted-foreground">
            <span className="flex items-center gap-1.5">
              <LiveDot />
              <span className="tabular">
                <span className="font-medium text-foreground">{counts.running ?? 0}</span> running
              </span>
            </span>
            <span className="tabular">
              <span className="font-medium text-foreground">{counts.queued ?? 0}</span> queued
            </span>
            <span className="hidden h-3.5 w-px bg-border md:block" />
            <span className="hidden items-center gap-2.5 md:flex">
              {mobile ? null : stats.data ? <FinishedSparkline hourly={stats.data.hourly ?? []} /> : <Skeleton className="h-6 w-[132px]" />}
              <Tooltip>
                <TooltipTrigger asChild>
                  <span className="tabular">
                    <span className="font-medium text-foreground">{hourlyTotal}</span> in 24h · {passRate}% passed
                  </span>
                </TooltipTrigger>
                <TooltipContent side="bottom">Jobs finished in the last 24 hours{filtered ? " (filtered)" : ""}</TooltipContent>
              </Tooltip>
            </span>
          </div>
        </div>

        <div role="table" aria-label="Jobs" className="flex-1">
          {error ? (
            <div className="p-4">
              <LoadError error={error} what="the queue" />
            </div>
          ) : pending ? (
            <div className="space-y-px p-4">
              {Array.from({ length: 10 }, (_, i) => (
                <Skeleton key={i} className="h-8 w-full" />
              ))}
            </div>
          ) : sections.length === 0 && filtered ? (
            <div className="flex flex-col items-center justify-center gap-2 py-24 text-center">
              <CircleDashedIcon className="size-6 text-faint" />
              <p className="text-sm font-medium">No jobs match these filters</p>
              <Button variant="outline" size="sm" onClick={() => navigate({ to: "/", search: {} })}>
                Clear filters
              </Button>
            </div>
          ) : sections.length === 0 ? (
            <div className="mx-auto flex max-w-md flex-col items-center gap-2 px-6 py-24 text-center">
              <CircleDashedIcon className="size-6 text-faint" />
              <p className="text-sm font-medium">No jobs yet</p>
              <p className="text-sm text-muted-foreground">Submit one from a git work tree; it shows up here as soon as it is queued.</p>
              <code className="mt-2 rounded-md border bg-subtle px-3 py-2 text-left font-mono text-xs">pitlane run --project NAME --title &quot;What this tests&quot; -- make test</code>
            </div>
          ) : (
            sections.map((s) => (
              <div key={s.key} role="rowgroup">
                <SectionHeader s={s} />
                {s.jobs.map((j) => (
                  <Row
                    key={j.id}
                    job={j}
                    now={now}
                    selected={selected === j.id}
                    position={position.get(j.id)}
                  />
                ))}
              </div>
            ))
          )}
          {!error && !pending && more && (
            <LoadMore
              list={finished}
              shown={finished.items.length}
              note={search.q ? "the text filter searches only these" : search.group ? "groups hold only these" : undefined}
            />
          )}
          {!pending && sections.length > 0 && (
            <div className="hidden items-center gap-4 px-5 py-3 text-2xs text-faint md:flex">
              <span className="flex items-center gap-1">
                <Kbd>J</Kbd>
                <Kbd>K</Kbd> move
              </span>
              <span className="flex items-center gap-1">
                <Kbd>↵</Kbd> open
              </span>
              {can("submit") && (
                <span className="flex items-center gap-1">
                  <Kbd>C</Kbd> cancel
                </span>
              )}
              <span className="flex items-center gap-1">
                <Kbd>/</Kbd> filter
              </span>
            </div>
          )}
        </div>
      </div>
    </Page>
  )
}
