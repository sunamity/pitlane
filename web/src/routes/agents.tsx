import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { BotIcon, ExternalLinkIcon, GitBranchIcon, ListFilterIcon } from "lucide-react"
import { Avatar, httpUrl } from "@/components/bits"
import { JobName, jobLabel, ScopeName } from "@/components/job-name"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import type { AgentJob, AgentSession } from "@/lib/api/types"
import { formatAgo, formatDateTime, formatDuration, plural } from "@/lib/format"
import type { QueueSearch } from "@/routes/queue"

const WINDOWS = [
  { hours: 24, label: "24h" },
  { hours: 72, label: "3 days" },
  { hours: 168, label: "7 days" },
]

/** The queue filter that shows one session's jobs: its session or agent label, else its token. */
function queueFilter(s: AgentSession): QueueSearch {
  if (s.session) return { label: `session=${s.session}` }
  if (s.agent) return { label: `agent=${s.agent}` }
  return { q: s.token }
}

function JobPip({ job: j, now }: { job: AgentJob; now: number }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Link to="/jobs/$id" params={{ id: j.id }} className="flex size-6 items-center justify-center rounded-md hover:bg-hover" aria-label={`${stateLabel(j.state)}: ${jobLabel(j)}`}>
          <StatusIcon state={j.state} />
        </Link>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 flex-col items-start gap-0.5">
        <span className="font-medium"><JobName job={j} /></span>
        <span className="text-muted-foreground">
          {stateLabel(j.state)} · {j.project}/{j.scope} · {formatAgo(j.finished_at ?? j.created_at, now)}
        </span>
      </TooltipContent>
    </Tooltip>
  )
}

function Current({ job: j, now }: { job: AgentJob; now: number }) {
  const since = j.started_at ?? j.created_at
  return (
    <Link to="/jobs/$id" params={{ id: j.id }} className="flex min-w-0 items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-hover">
      <StatusIcon state={j.state} />
      <span className="min-w-0 truncate font-medium"><JobName job={j} /></span>
      {j.title && (
        <span className="hidden shrink-0 text-xs text-muted-foreground sm:inline">
          <ScopeName job={j} />
        </span>
      )}
      <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular">
        {j.state === "running" ? `running ${formatDuration(now - Date.parse(since))}` : `queued ${formatAgo(since, now)}`}
      </span>
    </Link>
  )
}

function Count({ n, label, className }: { n: number; label: string; className?: string }) {
  return (
    <span className="tabular">
      <span className={n ? className : "text-faint"}>{n}</span> <span className="text-muted-foreground">{label}</span>
    </span>
  )
}

function SessionCard({ s, now }: { s: AgentSession; now: number }) {
  const navigate = useNavigate()
  const link = httpUrl(s.link)
  const name = s.session_title || s.session || s.agent || s.token
  const active = s.running + s.queued > 0
  const branch = s.branch && (
    <>
      <GitBranchIcon className="size-3 shrink-0" />
      <span className="truncate font-mono text-2xs">{s.branch}</span>
    </>
  )
  return (
    <div data-agent-session={s.key} className="rounded-lg border bg-card">
      <div className="flex items-start gap-3 px-4 pt-3 pb-2.5">
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border bg-subtle text-muted-foreground">
          {s.agent || s.session ? <BotIcon className="size-4" /> : <Avatar name={s.token} className="size-5" />}
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            {active && <span className="size-1.5 shrink-0 rounded-full bg-st-running" aria-label="active" />}
            <span className="min-w-0 truncate text-sm font-medium" title={name}>
              {name}
            </span>
            {link && (
              <a href={link} target="_blank" rel="noreferrer noopener" className="shrink-0 text-muted-foreground hover:text-foreground" aria-label="Open the session">
                <ExternalLinkIcon className="size-3.5" />
              </a>
            )}
          </div>
          <div className="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-muted-foreground wrap-anywhere [&>span]:min-w-0">
            {s.agent && <span className="text-foreground/80">{s.agent}</span>}
            {s.model && (
              <>
                {s.agent && <span className="text-faint">·</span>}
                <span>{s.model}</span>
              </>
            )}
            {(s.agent || s.model) && <span className="text-faint">·</span>}
            <span>token {s.token}</span>
            {s.session && s.session_title && (
              <>
                <span className="text-faint">·</span>
                <span className="font-mono text-2xs">{s.session}</span>
              </>
            )}
          </div>
          {/* On a narrow screen the branch goes under the session, leaving the title its width. */}
          {branch && <span className="mt-0.5 flex min-w-0 items-center gap-1 text-xs text-muted-foreground sm:hidden">{branch}</span>}
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1 text-xs">
          <Tooltip>
            <TooltipTrigger asChild>
              <span className="text-muted-foreground tabular">{formatAgo(s.last_activity, now)}</span>
            </TooltipTrigger>
            <TooltipContent side="left">Last activity {formatDateTime(s.last_activity)}</TooltipContent>
          </Tooltip>
          {branch && <span className="hidden max-w-52 items-center gap-1 text-muted-foreground sm:inline-flex">{branch}</span>}
        </div>
      </div>
      {s.current && (
        <div className="border-t px-2 py-1">
          <Current job={s.current} now={now} />
        </div>
      )}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 border-t px-4 py-2 text-xs">
        <Count n={s.passed} label="passed" className="text-st-passed" />
        <Count n={s.failed} label="failed" className="text-st-failed" />
        <Count n={s.running} label="running" className="text-st-running" />
        <Count n={s.queued} label="queued" className="text-foreground" />
        {/* The newest jobs and the queue filter stay together, at the right even when they wrap. */}
        <span className="ml-auto flex items-center gap-x-4">
          <span className="flex items-center gap-0.5">
            {(s.jobs ?? []).map((j) => (
              <JobPip key={j.id} job={j} now={now} />
            ))}
          </span>
          <Button variant="ghost" size="xs" className="-mr-2 text-muted-foreground" onClick={() => navigate({ to: "/", search: queueFilter(s) })}>
            <ListFilterIcon /> Jobs
          </Button>
        </span>
      </div>
    </div>
  )
}

export function AgentsPage() {
  const search = useSearch({ from: "/app/agents" })
  const navigate = useNavigate({ from: "/agents" })
  const hours = search.hours ?? 24
  const now = useNow(5_000)
  const agents = useQuery(q.agents(hours))
  const list = agents.data ?? []
  const active = list.filter((s) => s.running + s.queued > 0).length
  return (
    <Page crumbs={[{ label: "Agents" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <PageTitle
          title="Agents"
          sub={
            agents.data ? (
              <span className="tabular">
                {plural(list.length, "session")} in the last {WINDOWS.find((w) => w.hours === hours)?.label ?? `${hours}h`} · {active} with jobs running or queued
              </span>
            ) : undefined
          }
        >
          <Tabs value={String(hours)} onValueChange={(v) => navigate({ search: { hours: Number(v) === 24 ? undefined : Number(v) }, replace: true })}>
            <TabsList className="h-7">
              {WINDOWS.map((w) => (
                <TabsTrigger key={w.hours} value={String(w.hours)} className="px-2 text-xs">
                  {w.label}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>
        </PageTitle>
        <div className="grid grid-cols-1 gap-3">
          {agents.isError ? (
            <LoadError error={agents.error} what="agents" />
          ) : agents.isPending ? (
            Array.from({ length: 3 }, (_, i) => <Skeleton key={i} className="h-32 w-full rounded-lg" />)
          ) : list.length === 0 ? (
            <EmptyState icon={BotIcon} title="No agent sessions in this window">
              <p className="max-w-md text-sm text-muted-foreground">
                Coding agents show up here by session. Set <code className="font-mono text-xs">PITLANE_AGENT</code> and{" "}
                <code className="font-mono text-xs">PITLANE_SESSION</code> (and optionally <code className="font-mono text-xs">PITLANE_SESSION_TITLE</code>,{" "}
                <code className="font-mono text-xs">PITLANE_MODEL</code>, <code className="font-mono text-xs">PITLANE_LINK</code>) in the agent&apos;s environment; <code className="font-mono text-xs">pitlane run</code>,{" "}
                <code className="font-mono text-xs">pitlane submit</code> and <code className="font-mono text-xs">pitlane mcp</code> add them as labels.
              </p>
            </EmptyState>
          ) : (
            list.map((s) => <SessionCard key={s.key} s={s} now={now} />)
          )}
        </div>
        <p className="mt-4 text-xs text-muted-foreground">
          Jobs are grouped by their <code className="font-mono">session</code> label (per token that submitted them), else <code className="font-mono">agent</code>, else the token. Each card shows the five newest jobs.
        </p>
      </div>
    </Page>
  )
}
