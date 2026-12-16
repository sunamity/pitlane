import * as React from "react"
import { Link, useParams } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { ArrowUpToLineIcon, BanIcon, BotIcon, ChevronRightIcon, CopyIcon, DownloadIcon, ExternalLinkIcon, FileIcon, GitBranchIcon, InfoIcon, MoreHorizontalIcon } from "lucide-react"
import { useAppActions } from "@/components/app-actions"
import { AGENT_DETAIL_LABELS, Avatar, CommitChip, CopyButton, httpUrl, LabelChip, orderedLabels, useCopy } from "@/components/bits"
import { JobName } from "@/components/job-name"
import { LogViewer } from "@/components/log-viewer"
import { CollapsibleMarkdown } from "@/components/markdown"
import { Page } from "@/components/shell"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { YamlBlock } from "@/components/yaml-block"
import { Button } from "@/components/ui/button"
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useIsMobile } from "@/hooks/use-mobile"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { isFinal, jobTotal, type Job, type PitlaneEvent } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatBytes, formatCpus, formatDateTime, formatDuration, formatTime } from "@/lib/format"
import { downloadLog, LOG_TAIL, saveBlob, useJobLog } from "@/hooks/use-job-log"
import { useSession } from "@/lib/session"
import { useHotkeys } from "@/lib/hotkeys"
import { byPredictedStart, waitText } from "@/lib/queue"
import { cn } from "@/lib/utils"
import { toYAML } from "@/lib/yaml"

function fromBase64(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

/**
 * What the job costs, side by side: declared (scope plus services; the container limits), what
 * the scope's runs taught the scheduler, what the scheduler counts it as, and what its last
 * attempt measured.
 */
function CostTable({ job: j }: { job: Job }) {
  const settings = useQuery(q.settings())
  const t = jobTotal(j.spec)
  // The containers' hard memory limit when scheduled below declared (memory_limit_factor).
  const factor = settings.data ? (settings.data.memory_limit_factor ?? 1.5) : 0
  const limit = j.sched_cost && factor > 0 && j.sched_cost.memory < t.memory ? Math.min(t.memory, j.sched_cost.memory * factor) : undefined
  const e = j.estimate
  const u = j.usage
  const rows: { k: string; note?: string; cpu: string; mem: string; time?: string; strong?: boolean }[] = [
    { k: "Declared", note: Object.keys(j.spec.services ?? {}).length ? "incl. services" : undefined, cpu: formatCpus(t.cpus), mem: formatBytes(t.memory), time: j.spec.timeout_s ? `≤ ${formatDuration(j.spec.timeout_s * 1000)}` : undefined },
  ]
  if (e && e.samples > 0)
    rows.push({ k: "Learned", note: e.passed < e.samples ? `${e.samples} runs, ${e.passed} passed` : `${e.samples} ${e.samples === 1 ? "run" : "runs"}`, cpu: formatCpus(e.cpus), mem: formatBytes(e.memory), time: `${formatDuration(e.duration_s * 1000)} · p90 ${formatDuration(e.duration_p90_s * 1000)}` })
  if (j.sched_cost) rows.push({ k: "Scheduled", note: [j.state === "queued" ? "if it started now" : "frozen at start", limit && `hard limit ${formatBytes(limit)}`].filter(Boolean).join(" · "), cpu: formatCpus(j.sched_cost.cpus), mem: formatBytes(j.sched_cost.memory), strong: true })
  if (u && u.samples > 0)
    rows.push({ k: "Measured", note: `peak · avg (p95 ${formatCpus(u.p95_cpus)})`, cpu: formatCpus(u.avg_cpus), mem: formatBytes(u.peak_memory), time: formatDuration(u.duration_ms) })
  return (
    <div data-cost-table className="overflow-hidden rounded-md border text-xs">
      <div className="grid grid-cols-[minmax(0,1fr)_52px_64px] gap-2 border-b bg-subtle px-2.5 py-1 text-2xs text-muted-foreground">
        <span />
        <span className="text-right">CPU</span>
        <span className="text-right">Memory</span>
      </div>
      {rows.map((r) => (
        <div key={r.k} className="grid grid-cols-[minmax(0,1fr)_52px_64px] items-baseline gap-2 border-b px-2.5 py-1.5 last:border-b-0">
          <span className="min-w-0">
            <span className={cn("block", r.strong ? "font-medium text-foreground" : "text-foreground/85")}>{r.k}</span>
            {(r.note || r.time) && <span className="block text-2xs text-muted-foreground">{[r.note, r.time].filter(Boolean).join(" · ")}</span>}
          </span>
          <span className={cn("text-right tabular", r.strong && "font-medium")}>{r.cpu}</span>
          <span className={cn("text-right tabular", r.strong && "font-medium")}>{r.mem}</span>
        </div>
      ))}
      {(e?.passed ?? 0) < 3 && (
        <p className="border-t bg-subtle/50 px-2.5 py-1.5 text-2xs text-muted-foreground">
          The scheduler uses this scope&apos;s learned cost from 3 passed runs; until then it counts the declared cost.
        </p>
      )}
    </div>
  )
}

/**
 * What a running attempt does before its command, from the phase its machine reports with each
 * heartbeat: setting up (images, checkout), or starting its services and waiting for their
 * readiness checks. Only shown in those two phases; the page cannot tell which services already
 * passed their check, so it names every one that has a check.
 */
function SetupLine({ job: j }: { job: Job }) {
  if (j.phase === "setup") return <span data-setup>Setting up · the command has not started</span>
  const checked = Object.entries(j.spec.services ?? {})
    .filter(([, s]) => s.ready)
    .map(([name]) => name)
    .sort()
  if (!checked.length) return <span data-setup>Starting services</span>
  return (
    <span data-setup>
      Waiting for {checked.length === 1 ? "service" : "services"}{" "}
      {checked.map((n, i) => (
        <React.Fragment key={n}>
          {i > 0 && ", "}
          <b className="font-mono text-xs font-medium text-foreground">{n}</b>
        </React.Fragment>
      ))}{" "}
      to be ready
    </span>
  )
}

function Summary({ job: j, now }: { job: Job; now: number }) {
  const jobs = useQuery({ ...q.jobs({ states: ["queued"], limit: 400 }), enabled: j.state === "queued" })
  const position = React.useMemo(() => byPredictedStart(jobs.data ?? []).findIndex((x) => x.id === j.id) + 1, [jobs.data, j.id])
  const dur = j.started_at ? (j.finished_at ? Date.parse(j.finished_at) : now) - Date.parse(j.started_at) : undefined
  const parts: React.ReactNode[] = []
  switch (j.state) {
    case "running":
      parts.push(<>Running for <b className="font-medium text-foreground tabular">{formatDuration(dur!)}</b> on <b className="font-medium text-foreground">{j.machine}</b></>)
      if (j.cancel_requested) parts.push(<span className="text-st-failed">Stopping</span>)
      else if (j.preempt_requested) parts.push(<span className="text-st-lost">Being preempted for a higher-priority job</span>)
      else if (j.phase === "setup" || j.phase === "services") parts.push(<SetupLine job={j} />)
      break
    case "queued": {
      const pos = position
      const { reason, prediction } = waitText(j, now)
      parts.push(<>Waiting <b className="font-medium text-foreground tabular">{formatDuration(now - Date.parse(j.created_at))}</b></>)
      if (pos) parts.push(<>#{pos} in queue</>)
      parts.push(<span data-wait-reason>{reason}</span>)
      if (prediction) parts.push(<span className="text-brand">{prediction}</span>)
      break
    }
    case "passed":
    case "failed":
      parts.push(
        j.cached_from ? (
          <span data-cached-from={j.cached_from}>
            Passed from the cache of job{" "}
            <Link to="/jobs/$id" params={{ id: j.cached_from }} className="font-mono text-xs font-medium text-foreground hover:underline">
              {j.cached_from.slice(0, 8)}
            </Link>
          </span>
        ) : (
          <>
            {stateLabel(j.state)} with exit code{" "}
            <span className={cn("rounded-[4px] px-1 font-mono text-xs", j.exit_code ? "bg-st-failed/12 text-st-failed" : "bg-st-passed/12 text-st-passed")}>{j.exit_code}</span>
            {dur !== undefined && <> after <b className="font-medium text-foreground tabular">{formatDuration(dur)}</b></>}
            {j.machine && <> on <b className="font-medium text-foreground">{j.machine}</b></>}
          </>
        ),
      )
      break
    default:
      parts.push(<>{stateLabel(j.state)}{j.machine && <> on <b className="font-medium text-foreground">{j.machine}</b></>}</>)
  }
  if (j.finished_at) parts.push(<>{formatAgo(j.finished_at, now)}</>)
  if (j.preemptions) parts.push(<span className="text-st-lost">preempted {j.preemptions}×</span>)
  if (j.oom_retries) parts.push(<span className="text-st-lost">killed for memory {j.oom_retries}×, now at its declared memory</span>)
  if (j.title) parts.unshift(<span className="font-medium text-foreground/80">{j.project}/{j.scope}</span>)
  return (
    <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground">
      {parts.map((p, i) => (
        <React.Fragment key={i}>
          {i > 0 && <span className="text-faint">·</span>}
          <span>{p}</span>
        </React.Fragment>
      ))}
    </p>
  )
}

function Header({ job: j, now }: { job: Job; now: number }) {
  const { requestCancel, prioritize } = useAppActions()
  const { can, canCancel } = useSession()
  const { copy } = useCopy()
  const active = !isFinal(j.state)
  return (
    <div className="border-b px-4 pt-4 pb-3.5 md:px-6">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:gap-4">
        <div className="min-w-0 flex-1 space-y-1.5">
          <div className="flex min-w-0 items-start gap-2.5">
            <StatusIcon state={j.state} size={16} className="self-start mt-[5px]" />
            <h1 className="line-clamp-2 min-w-0 text-lg font-semibold tracking-[-0.01em] text-pretty wrap-anywhere">
              <JobName job={j} />
            </h1>
            <span className="mt-[3px] shrink-0 rounded-[5px] border px-1.5 py-px text-2xs font-medium text-muted-foreground">{stateLabel(j.state)}</span>
          </div>
          <Summary job={j} now={now} />
          {j.group && (
            <Link to="/groups/$id" params={{ id: j.group }} className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground" data-group-link>
              Shard {j.shard} of {j.shards} <ChevronRightIcon className="size-3" /> all shards
            </Link>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {j.state === "queued" && can("operate") && (
            <Tooltip>
              <TooltipTrigger asChild>
                <Button variant="outline" size="sm" onClick={() => prioritize(j)} className="shadow-none">
                  <ArrowUpToLineIcon /> Prioritize
                </Button>
              </TooltipTrigger>
              <TooltipContent>Move to the front of the queue</TooltipContent>
            </Tooltip>
          )}
          {active && canCancel(j) && (
            <Tooltip>
              <TooltipTrigger asChild>
                <Button variant="outline" size="sm" onClick={() => requestCancel(j)} disabled={j.cancel_requested} className="shadow-none">
                  <BanIcon /> {j.cancel_requested ? "Stopping…" : "Cancel"}
                </Button>
              </TooltipTrigger>
              <TooltipContent>
                Cancel job <Kbd>C</Kbd>
              </TooltipContent>
            </Tooltip>
          )}
          <Tooltip>
            <TooltipTrigger asChild>
              <Button variant="outline" size="sm" onClick={() => copy(j.id, "Job id copied")} className="shadow-none" aria-label="Copy job id">
                <CopyIcon /> <span className="font-mono text-xs">{j.id.slice(0, 8)}</span>
              </Button>
            </TooltipTrigger>
            <TooltipContent className="font-mono">{j.id}</TooltipContent>
          </Tooltip>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label="More">
                <MoreHorizontalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-52">
              <DropdownMenuItem onSelect={() => copy(j.commit, "Commit copied")}>
                <CopyIcon /> Copy commit
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => copy(`pitlane wait ${j.id}`, "Command copied")}>
                <CopyIcon /> Copy <span className="font-mono text-xs">pitlane wait</span>
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => copy(`pitlane logs ${j.id} --follow`, "Command copied")}>
                <CopyIcon /> Copy <span className="font-mono text-xs">pitlane logs</span>
              </DropdownMenuItem>
              {active && canCancel(j) && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem variant="destructive" onSelect={() => requestCancel(j)}>
                    <BanIcon /> Cancel job…
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>
      <div className="mt-3 flex flex-wrap items-center gap-1.5">
        <CommitChip sha={j.commit} />
        {(j.branch || j.repo) && (
          <span className="inline-flex h-5 max-w-72 min-w-0 items-center gap-1 rounded-[5px] border px-1.5 text-2xs" title={[j.repo, j.branch].filter(Boolean).join(" @ ")}>
            <GitBranchIcon className="size-3 shrink-0 text-muted-foreground" />
            {j.repo && <span className="truncate text-muted-foreground">{j.repo}</span>}
            {j.repo && j.branch && <span className="text-faint">@</span>}
            {j.branch && <span className="truncate font-mono text-foreground/85">{j.branch}</span>}
          </span>
        )}
        {orderedLabels(j.labels, AGENT_DETAIL_LABELS).map(([k, v]) => (
          <LabelChip key={k} k={k} v={v} />
        ))}
      </div>
      {j.description && <CollapsibleMarkdown source={j.description} className="mt-3 max-w-[76ch]" data-description />}
      {j.cached_from && (
        <div data-cached className="mt-3 flex items-start gap-2 rounded-md border bg-subtle px-3 py-2 text-sm">
          <InfoIcon className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" />
          <span className="text-foreground/90">
            Cached: job{" "}
            <Link to="/jobs/$id" params={{ id: j.cached_from }} className="font-mono text-xs font-medium hover:underline">
              {j.cached_from}
            </Link>{" "}
            passed with the same inputs, so this job was not run again. Its log and outputs are shown here.
            Run with <code className="font-mono text-xs">--no-cache</code> to force a real run.
          </span>
        </div>
      )}
      {j.reason && !j.cached_from && (
        <div
          className={cn(
            "mt-3 flex items-start gap-2 rounded-md border px-3 py-2 text-sm",
            j.state === "lost" || j.state === "error" ? "border-st-lost/30 bg-st-lost/8" : "bg-subtle",
          )}
        >
          <InfoIcon className={cn("mt-0.5 size-3.5 shrink-0", j.state === "lost" || j.state === "error" ? "text-st-lost" : "text-muted-foreground")} />
          <span className="text-foreground/90">{j.reason}</span>
        </div>
      )}
    </div>
  )
}

function Section({ title, children, right, className }: { title: string; children: React.ReactNode; right?: React.ReactNode; className?: string }) {
  return (
    <section className={cn("border-b px-4 py-3.5 last:border-b-0", className)}>
      <div className="mb-2.5 flex items-center justify-between">
        <h2 className="text-xs font-medium text-muted-foreground">{title}</h2>
        {right}
      </div>
      {children}
    </section>
  )
}

function Prop({ k, children }: { k: string; children: React.ReactNode }) {
  return (
    <div className="grid grid-cols-[92px_minmax(0,1fr)] items-center gap-2 py-[3px] text-sm">
      <dt className="text-xs text-muted-foreground">{k}</dt>
      <dd className="min-w-0 truncate">{children}</dd>
    </div>
  )
}

function AgentProp({ labels }: { labels?: Record<string, string> | null }) {
  const l = labels ?? {}
  if (!l.agent && !l.session) return null
  const link = httpUrl(l.link)
  const name = l.session_title || l.session || l.agent
  return (
    <Prop k="Agent">
      <span className="flex min-w-0 items-center gap-1.5">
        <BotIcon className="size-3.5 shrink-0 text-muted-foreground" />
        <Link to="/agents" className="min-w-0 truncate hover:underline" title={[l.agent, l.session, l.model].filter(Boolean).join(" · ")}>
          {name}
        </Link>
        {l.model && <span className="shrink-0 text-2xs text-muted-foreground">{l.model}</span>}
        {link && (
          <a href={link} target="_blank" rel="noreferrer noopener" className="shrink-0 text-muted-foreground hover:text-foreground" aria-label="Open the session">
            <ExternalLinkIcon className="size-3" />
          </a>
        )}
      </span>
    </Prop>
  )
}

/** Where the job's built image came from: built here, loaded from the server, or already on the machine. */
function ImageProp({ job: j }: { job: Job }) {
  const im = j.image
  if (!j.spec.image_build) return null
  let text = "not yet"
  if (im?.source === "built") text = `built on ${im.built_by ?? j.machine}${im.build_ms ? ` in ${formatDuration(im.build_ms)}` : ""}`
  if (im?.source === "loaded") text = `loaded from server${im.built_by ? ` (built on ${im.built_by})` : ""}`
  if (im?.source === "local") text = "local (already on the machine)"
  return (
    <Prop k="Image">
      <span className="text-xs" title={im?.tag} data-testid="job-image">
        {text}
      </span>
    </Prop>
  )
}

function Details({ job: j, now }: { job: Job; now: number }) {
  const settings = useQuery(q.settings())
  const dur = j.started_at ? (j.finished_at ? Date.parse(j.finished_at) : now) - Date.parse(j.started_at) : undefined
  return (
    <dl>
      <Prop k="Status">
        <span className="inline-flex items-center gap-1.5">
          <StatusIcon state={j.state} /> {stateLabel(j.state)}
        </span>
      </Prop>
      {j.exit_code !== undefined && <Prop k="Exit code"><span className="font-mono text-xs">{j.exit_code}</span></Prop>}
      <Prop k="Machine">{j.machine ?? <span className="text-faint">—</span>}</Prop>
      <Prop k="Attempt">
        {j.attempt ? <span className="tabular">{j.attempt} <span className="text-muted-foreground">of {settings.data?.max_attempts ?? "…"}</span></span> : <span className="text-faint">—</span>}
      </Prop>
      <Prop k="Priority"><span className="tabular">{j.priority}</span></Prop>
      <Prop k="Commit"><CommitChip sha={j.commit} /></Prop>
      {j.branch && <Prop k="Branch"><span className="font-mono text-xs">{j.branch}</span></Prop>}
      {j.repo && <Prop k="Repository"><span className="text-xs">{j.repo}</span></Prop>}
      <AgentProp labels={j.labels} />
      <ImageProp job={j} />
      <Prop k="Project">
        <Link to="/projects" className="hover:underline">
          {j.project} <span className="text-muted-foreground">v{j.project_version}</span>
        </Link>
      </Prop>
      <Prop k="Submitted by">
        <span className="flex min-w-0 items-center gap-1.5">
          <Avatar name={j.submitted_by} /> <span className="truncate">{j.submitted_by}</span>
        </span>
      </Prop>
      <Prop k="Submitted"><Time iso={j.created_at} now={now} /></Prop>
      {j.started_at && <Prop k="Started"><Time iso={j.started_at} now={now} /></Prop>}
      {j.finished_at && <Prop k="Finished"><Time iso={j.finished_at} now={now} /></Prop>}
      {dur !== undefined && <Prop k="Duration"><span className="tabular">{formatDuration(dur)}</span></Prop>}
      <Prop k="Job id">
        <span className="inline-flex items-center gap-1">
          <span className="font-mono text-xs">{j.id}</span>
          <CopyButton text={j.id} label="Copy id" message="Job id copied" />
        </span>
      </Prop>
    </dl>
  )
}

function Time({ iso, now }: { iso: string; now: number }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="tabular">
          {formatTime(iso)} <span className="text-muted-foreground">· {formatAgo(iso, now)}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent>{formatDateTime(iso)}</TooltipContent>
    </Tooltip>
  )
}

function eventText(e: PitlaneEvent): { title: React.ReactNode; note?: string; tone: "muted" | "good" | "bad" | "warn" | "live" } {
  const d = e.data ?? {}
  switch (e.type) {
    case "job.queued":
      return { title: <>Queued{e.actor && <> by {e.actor}</>}</>, tone: "muted" }
    case "job.started":
      return { title: <>Attempt {String(d.attempt)} started on <b className="font-medium">{e.machine}</b></>, tone: "live" }
    case "job.requeued":
      if (d.infra) return { title: <>Infrastructure error on {e.machine}; retried on another machine</>, note: String(d.reason ?? ""), tone: "bad" }
      return { title: <>Requeued from {e.machine}</>, note: String(d.reason ?? ""), tone: "warn" }
    case "job.cancel_requested":
      return { title: <>Cancel requested{e.actor && <> by {e.actor}</>}</>, tone: "muted" }
    case "job.prioritized":
      return { title: <>Moved to front{e.actor && <> by {e.actor}</>}</>, tone: "muted" }
    case "job.phase":
      return {
        title: d.phase === "services" ? <>Starting services</> : d.phase === "running" ? <>Command started</> : <>Setting up</>,
        tone: "live",
      }
    case "job.preempted":
      return { title: <>Preempted on {e.machine} and requeued</>, note: d.reason ? String(d.reason) : undefined, tone: "warn" }
    case "job.finished": {
      const st = String(d.state)
      return {
        title: <>Finished: {st}{d.exit_code !== undefined && <> · exit {String(d.exit_code)}</>}</>,
        note: d.reason ? String(d.reason) : undefined,
        tone: st === "passed" ? "good" : st === "failed" || st === "error" ? "bad" : st === "lost" ? "warn" : "muted",
      }
    }
    default:
      return { title: e.type, tone: "muted" }
  }
}

const TONE: Record<string, string> = {
  muted: "bg-st-neutral",
  good: "bg-st-passed",
  bad: "bg-st-failed",
  warn: "bg-st-lost",
  live: "bg-st-running",
}

function Attempts({ job: j, now }: { job: Job; now: number }) {
  const events = useQuery(q.events({ job: j.id, limit: 200 }))
  const evs = (events.data ?? []).slice().reverse()
  if (events.isPending) return <Skeleton className="h-16" />
  return (
    <ol className="relative space-y-3 pl-4 before:absolute before:top-1.5 before:bottom-1.5 before:left-[3px] before:w-px before:bg-border">
      {evs.map((e) => {
        const t = eventText(e)
        return (
          <li key={e.seq} className="relative">
            <span className={cn("absolute top-1.5 -left-4 size-[7px] rounded-full ring-2 ring-background", TONE[t.tone])} />
            <div className="flex items-baseline justify-between gap-2 text-sm">
              <span className="min-w-0">{t.title}</span>
              <span className="shrink-0 text-2xs text-muted-foreground tabular" title={formatDateTime(e.at)}>
                {formatTime(e.at)}
              </span>
            </div>
            {t.note && <p className="mt-0.5 text-xs text-muted-foreground">{t.note}</p>}
          </li>
        )
      })}
      {j.state === "running" && (
        <li className="relative">
          <span className="absolute top-1.5 -left-4 size-[7px] animate-pulse rounded-full bg-st-running ring-2 ring-background" />
          <div className="text-sm text-muted-foreground">Running · {formatDuration(now - Date.parse(j.started_at!))}</div>
        </li>
      )}
    </ol>
  )
}

function Outputs({ job: j }: { job: Job }) {
  const outs = useQuery({ ...q.outputs(j.id), enabled: isFinal(j.state) })
  if (!isFinal(j.state)) return <p className="text-xs text-muted-foreground">Files the job writes to <code className="font-mono">$PITLANE_OUT</code> appear here when it finishes.</p>
  const entries = Object.entries(outs.data ?? {})
  if (!entries.length) return <p className="text-xs text-muted-foreground">No outputs.</p>
  return (
    <ul className="-mx-1.5">
      {entries.map(([name, b64]) => (
        <li key={name}>
          <button
            type="button"
            onClick={() => saveBlob(new Blob([fromBase64(b64) as BlobPart]), name.split("/").pop() || name)}
            className="group flex h-7 w-full items-center gap-2 rounded-md px-1.5 text-left text-sm hover:bg-hover"
          >
            <FileIcon className="size-3.5 text-muted-foreground" />
            <span className="truncate font-mono text-xs">{name}</span>
            <span className="ml-auto text-2xs text-muted-foreground tabular">{formatBytes(Math.floor((b64.length * 3) / 4) - (b64.endsWith("==") ? 2 : b64.endsWith("=") ? 1 : 0))}</span>
            <DownloadIcon className="size-3.5 text-muted-foreground opacity-0 group-hover:opacity-100" />
          </button>
        </li>
      ))}
    </ul>
  )
}

function Spec({ job: j }: { job: Job }) {
  const yaml = React.useMemo(() => toYAML(j.spec), [j.spec])
  const [open, setOpen] = React.useState(false)
  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <div className="flex items-center justify-between">
        <CollapsibleTrigger className="-ml-1 flex items-center gap-1 rounded px-1 py-0.5 text-xs font-medium text-muted-foreground hover:text-foreground">
          <ChevronRightIcon className={cn("size-3.5 transition-transform", open && "rotate-90")} />
          Frozen spec
          <span className="font-normal text-faint">· {j.project} v{j.project_version}</span>
        </CollapsibleTrigger>
        <CopyButton text={yaml} label="Copy YAML" message="Spec copied" />
      </div>
      {!open && <p className="mt-1 truncate pl-5 font-mono text-2xs text-muted-foreground">{j.spec.image}</p>}
      <CollapsibleContent>
        <YamlBlock source={yaml} className="mt-2 max-h-96 rounded-md border bg-subtle p-3" />
      </CollapsibleContent>
    </Collapsible>
  )
}

function SidePanel({ job, now }: { job: Job; now: number }) {
  return (
    <div>
      <Section title="Cost">
        <CostTable job={job} />
      </Section>
      <Section title="Details">
        <Details job={job} now={now} />
      </Section>
      <Section title="Attempts">
        <Attempts job={job} now={now} />
      </Section>
      <Section title="Outputs">
        <Outputs job={job} />
      </Section>
      <Section title="Spec" className="pb-4">
        <Spec job={job} />
      </Section>
    </div>
  )
}

export function JobPage() {
  const { id } = useParams({ from: "/app/jobs/$id" })
  const now = useNow()
  // The event stream refreshes the job; the slow interval only covers a dropped stream.
  const job = useQuery({ ...q.job(id), refetchInterval: (qq) => (qq.state.data && !isFinal(qq.state.data.state) ? 30_000 : false) })
  const live = job.data?.state === "running"
  const hasLog = !!job.data && job.data.state !== "queued" && job.data.state !== "withdrawn"
  const log = useJobLog(id, hasLog)
  const mobile = useIsMobile()
  const { requestCancel } = useAppActions()
  const { canCancel } = useSession()

  useHotkeys([{ keys: "c", handler: () => job.data && !isFinal(job.data.state) && canCancel(job.data) && requestCancel(job.data) }], [job.data])

  const crumbs = [{ label: "Queue", to: "/" }, { label: job.data ? `${job.data.project}/${job.data.scope}` : "…" }, { label: <span className="font-mono text-xs">{id.slice(0, 8)}</span> }]
  const download = () => void downloadLog(id, `${id}.log`).catch((e) => toastError(e, "Download failed"))

  if (job.isError) {
    return (
      <Page crumbs={[{ label: "Queue", to: "/" }, { label: id }]}>
        <div className="flex flex-col items-center gap-2 py-24 text-center">
          <p className="text-sm font-medium">Job not found</p>
          <p className="text-sm text-muted-foreground">
            No job has id <span className="font-mono">{id}</span>. Finished jobs are deleted after the retention period.
          </p>
          <Button asChild variant="outline" size="sm">
            <Link to="/">Back to the queue</Link>
          </Button>
        </div>
      </Page>
    )
  }
  if (!job.data) {
    return (
      <Page crumbs={crumbs}>
        <div className="space-y-3 p-6">
          <Skeleton className="h-6 w-64" />
          <Skeleton className="h-4 w-96" />
          <Skeleton className="h-[60vh] w-full" />
        </div>
      </Page>
    )
  }
  const j = job.data
  const logPane =
    j.state === "queued" || j.state === "withdrawn" ? (
      <div className="flex h-full min-h-48 flex-col items-center justify-center gap-1 rounded-lg border border-dashed text-center">
        <StatusIcon state={j.state} size={16} />
        <p className="mt-1 text-sm font-medium">{j.state === "queued" ? "Not started yet" : "Never ran"}</p>
        <p className="max-w-xs text-xs text-muted-foreground">{j.state === "queued" ? "The log streams here as soon as a machine leases the job." : "The job was withdrawn before any machine took it."}</p>
      </div>
    ) : log.version > 0 ? (
      <LogViewer
        lines={log.lines}
        version={log.version}
        live={live}
        startAtEnd={j.state === "failed" || j.state === "error" || j.state === "lost"}
        notice={
          log.error ? (
            <span className="text-st-lost">Reconnecting to the log… {(log.error as Error).message}</span>
          ) : log.skipped > 0 ? (
            <>
              Showing the last {formatBytes(LOG_TAIL)} of the log; the first {formatBytes(log.skipped)} are in the{" "}
              <button type="button" className="underline underline-offset-2 hover:text-foreground" onClick={download}>
                download
              </button>
              .
            </>
          ) : undefined
        }
        onDownload={download}
        className="h-full"
      />
    ) : (
      <Skeleton className="h-full w-full" />
    )

  return (
    <Page crumbs={crumbs} className="flex flex-col overflow-y-auto lg:overflow-hidden">
      <Header job={j} now={now} />
      {mobile ? (
        <Tabs defaultValue="log" className="gap-0 px-4 pt-3 pb-4">
          <TabsList className="mb-3 w-full">
            <TabsTrigger value="log">Log</TabsTrigger>
            <TabsTrigger value="details">Details</TabsTrigger>
          </TabsList>
          <TabsContent value="log" className="h-[68svh] flex-none">
            {logPane}
          </TabsContent>
          <TabsContent value="details" className="-mx-4 border-t">
            <SidePanel job={j} now={now} />
          </TabsContent>
        </Tabs>
      ) : (
        <div className="grid min-h-0 flex-1 lg:grid-cols-[minmax(0,1fr)_340px]">
          <div className="min-h-[70vh] p-3 lg:min-h-0 lg:p-4 lg:pr-3">{logPane}</div>
          <aside className="min-h-0 overflow-y-auto border-t lg:border-t-0 lg:border-l">
            <SidePanel job={j} now={now} />
          </aside>
        </div>
      )}
    </Page>
  )
}
