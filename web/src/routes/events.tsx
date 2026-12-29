import type * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useInfiniteQuery } from "@tanstack/react-query"
import { ServerIcon } from "lucide-react"
import { Avatar } from "@/components/bits"
import { LoadError } from "@/components/load-error"
import { LoadMore } from "@/components/load-more"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { StatusIcon } from "@/components/status-icon"
import { Skeleton } from "@/components/ui/skeleton"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import type { BudgetOverride, PitlaneEvent } from "@/lib/api/types"
import { budgetText, formatAgo, formatDateTime, formatDiskGiB } from "@/lib/format"
import { usePages } from "@/lib/pages"
import { cn } from "@/lib/utils"

// Groups of event types for the filter; each is a `types` query.
const GROUPS: { key: string; label: string; types: string[] }[] = [
  { key: "jobs", label: "Jobs", types: ["job.queued", "job.started", "job.requeued", "job.finished", "job.cancel_requested", "job.prioritized", "job.preempted"] },
  { key: "finished", label: "Finished", types: ["job.finished"] },
  { key: "machines", label: "Machines", types: ["machine.joined", "machine.invited", "machine.requested", "machine.approved", "machine.rejected", "machine.state", "machine.budget", "machine.disk_low", "machine.disk_ok", "machine.unhealthy", "machine.healthy", "machine.quarantined", "machine.unquarantined", "machine.removed"] },
  { key: "config", label: "Projects & settings", types: ["project.applied", "settings.changed"] },
  { key: "tokens", label: "Tokens", types: ["token.created", "token.revoked"] },
]

function JobRef({ e }: { e: PitlaneEvent }) {
  if (!e.job_id) return null
  const title = typeof e.data?.title === "string" ? e.data.title : undefined
  return (
    <Link to="/jobs/$id" params={{ id: e.job_id }} className="text-foreground hover:underline">
      {title ?? <span className="font-mono text-xs">{e.job_id.slice(0, 8)}</span>}
    </Link>
  )
}

function describe(e: PitlaneEvent) {
  const d = e.data ?? {}
  const scope = e.project && d.scope ? `${e.project}/${String(d.scope)}` : e.project
  switch (e.type) {
    case "job.queued":
      return <>queued <JobRef e={e} />{scope && <span className="text-muted-foreground"> · {scope}</span>}</>
    case "job.started":
      return <>started <JobRef e={e} /> on <b className="font-medium">{e.machine}</b> (attempt {String(d.attempt)})</>
    case "job.requeued":
      return <>requeued <JobRef e={e} /> from {e.machine}{d.reason ? `: ${String(d.reason)}` : ""}</>
    case "job.finished":
      return <><JobRef e={e} /> finished {String(d.state)}{d.exit_code !== undefined && d.exit_code !== null && <> (exit {String(d.exit_code)})</>}</>
    case "job.cancel_requested":
      return <>asked to cancel <JobRef e={e} /></>
    case "job.prioritized":
      return <>moved <JobRef e={e} /> to the front</>
    case "job.preempted":
      return <>preempted <JobRef e={e} /> on {e.machine}</>
    case "machine.state":
      return <>set <b className="font-medium">{e.machine}</b> to {String(d.state)}</>
    case "machine.budget": {
      const b = d.budget as BudgetOverride | undefined
      return d.reset ? (
        <>reset the budget of <b className="font-medium">{e.machine}</b> to its own</>
      ) : (
        <>set the budget of <b className="font-medium">{e.machine}</b> to {b && budgetText(b)}</>
      )
    }
    case "machine.disk_low":
      return <><b className="font-medium">{e.machine}</b> is low on disk{typeof d.disk_free === "number" ? `: ${formatDiskGiB(d.disk_free)} GiB free` : ""}{typeof d.min_free_disk === "number" ? `, below ${formatDiskGiB(d.min_free_disk)} GiB` : ""}; takes no new jobs</>
    case "machine.disk_ok":
      return <><b className="font-medium">{e.machine}</b> has disk space again{typeof d.disk_free === "number" ? `: ${formatDiskGiB(d.disk_free)} GiB free` : ""}</>
    case "machine.unhealthy":
      return <><b className="font-medium">{e.machine}</b> is unhealthy{d.reason ? `: ${String(d.reason)}` : ""}; takes no jobs</>
    case "machine.healthy":
      return <><b className="font-medium">{e.machine}</b> is healthy again</>
    case "machine.quarantined":
      return <>quarantined <b className="font-medium">{e.machine}</b> for {String(d.wait ?? "")} after {String(d.errors ?? "")} infrastructure errors in a row{d.reason ? `: ${String(d.reason)}` : ""}</>
    case "machine.unquarantined":
      return <>lifted the quarantine of <b className="font-medium">{e.machine}</b>{d.reason ? ` (${String(d.reason)})` : ""}</>
    case "machine.joined":
      return <><b className="font-medium">{e.machine}</b> joined{d.platform ? ` (${String(d.platform)})` : ""}</>
    case "machine.invited":
      return <>created a join code</>
    // A join request's code and address are •••• below admin.
    case "machine.requested":
      return <><b className="font-medium">{String(d.name ?? "")}</b> asked to join{d.platform ? ` (${String(d.platform)})` : ""}{d.verify ? <span className="text-muted-foreground"> · {String(d.verify)}</span> : null}</>
    case "machine.approved":
      return <>approved <b className="font-medium">{String(d.name ?? "")}</b> to join{d.verify ? <span className="text-muted-foreground"> · {String(d.verify)}</span> : null}</>
    case "machine.rejected":
      return <>rejected <b className="font-medium">{String(d.name ?? "")}</b>{d.verify ? <span className="text-muted-foreground"> · {String(d.verify)}</span> : null}</>
    case "machine.removed":
      return <>removed <b className="font-medium">{e.machine}</b></>
    case "project.applied":
      return <>applied <Link to="/projects/$name" params={{ name: e.project ?? "" }} className="font-medium hover:underline">{e.project}</Link> v{String(d.version)}</>
    case "settings.changed":
      return <>changed the settings</>
    case "token.created":
      return <>created token <b className="font-medium">{String(d.name ?? "")}</b></>
    case "token.revoked":
      return <>revoked token <b className="font-medium">{String(d.name ?? "")}</b></>
    default:
      return <>{e.type}</>
  }
}

/** Gives a truncated element its whole text as its title when hovered (a description is markup,
 * not a string, until it is rendered). */
function titleFromText(e: React.MouseEvent<HTMLElement>) {
  e.currentTarget.title = e.currentTarget.textContent ?? ""
}

export function EventsPage() {
  const now = useNow(10_000)
  const { type } = useSearch({ from: "/app/events" })
  const navigate = useNavigate()
  const group = GROUPS.find((g) => g.key === type)
  const events = usePages(useInfiniteQuery(q.eventPages(group?.types)), (e) => e.seq)
  const list = events.items
  return (
    <Page crumbs={[{ label: "Events" }]}>
      <div className="mx-auto max-w-[920px] px-4 py-5 md:px-6">
        <PageTitle title="Events" sub="Everything that happened on this server, newest first and live. Events with an actor are the audit log." />
        <div className="mb-3 flex flex-wrap gap-1.5" role="tablist" aria-label="Event types">
          {[{ key: "", label: "All" }, ...GROUPS].map((g) => (
            <button
              key={g.key}
              type="button"
              role="tab"
              aria-selected={(type ?? "") === g.key}
              onClick={() => navigate({ to: "/events", search: g.key ? { type: g.key } : {}, replace: true })}
              className={cn(
                "h-7 rounded-md border px-2.5 text-xs transition-colors",
                (type ?? "") === g.key ? "border-border bg-accent font-medium text-foreground" : "border-transparent text-muted-foreground hover:bg-hover hover:text-foreground",
              )}
            >
              {g.label}
            </button>
          ))}
        </div>
        {events.error && list.length === 0 ? (
          <LoadError error={events.error} what="events" />
        ) : events.isPending ? (
          <Skeleton className="h-64 rounded-lg" />
        ) : list.length === 0 ? (
          <p className="rounded-lg border border-dashed py-12 text-center text-sm text-muted-foreground">No events{group ? ` of this kind` : ""} yet.</p>
        ) : (
          <ol className="rounded-lg border bg-card">
            {list.map((e) => {
              const st = e.type === "job.finished" ? String(e.data?.state ?? "") : e.type === "job.started" ? "running" : e.type === "job.queued" ? "queued" : e.type === "job.preempted" ? "preempted" : undefined
              return (
                <li key={e.seq} className="grid grid-cols-[16px_minmax(0,1fr)_auto] items-center gap-3 border-b border-border/60 px-4 py-2 text-sm last:border-0">
                  <span className="flex justify-center">{st ? <StatusIcon state={st} /> : <span className="size-1.5 rounded-full bg-st-neutral" />}</span>
                  <span className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 sm:flex-nowrap">
                    {e.actor?.startsWith("machine:") ? (
                      <>
                        <ServerIcon className="size-3.5 shrink-0 text-muted-foreground" />
                        <span className="max-w-[calc(100%-1.5rem)] min-w-0 truncate font-medium sm:max-w-none sm:shrink-0" title={e.actor.slice("machine:".length)}>
                          {e.actor.slice("machine:".length)}
                        </span>
                      </>
                    ) : e.actor ? (
                      <>
                        <Avatar name={e.actor} />
                        <span className="max-w-[calc(100%-1.5rem)] min-w-0 truncate font-medium sm:max-w-none sm:shrink-0" title={e.actor}>
                          {e.actor}
                        </span>
                      </>
                    ) : (
                      <span className="shrink-0 text-muted-foreground">system</span>
                    )}
                    {/* On a phone the description takes its own line under who did it. */}
                    <span className="min-w-0 basis-full truncate text-muted-foreground sm:basis-auto [&_b]:text-foreground" onMouseEnter={titleFromText}>
                      {describe(e)}
                    </span>
                  </span>
                  <span className="text-xs text-muted-foreground tabular" title={formatDateTime(e.at)}>
                    {formatAgo(e.at, now)}
                  </span>
                </li>
              )
            })}
            {events.more && (
              <li>
                <LoadMore list={events} shown={list.length} className="border-b-0 md:px-4" />
              </li>
            )}
          </ol>
        )}
      </div>
    </Page>
  )
}
