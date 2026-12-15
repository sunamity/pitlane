import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { GaugeIcon } from "lucide-react"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { DataTable, PageTitle } from "@/components/simple-table"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { q } from "@/lib/api/queries"
import type { Profile } from "@/lib/api/types"
import { formatBytes, formatCpus, formatDuration } from "@/lib/format"
import { cn } from "@/lib/utils"

/** Learned as a share of declared: a hairline bar, the declared cost being the full width. */
function Share({ learned, declared, children }: { learned: number; declared: number; children: React.ReactNode }) {
  const pct = declared > 0 ? Math.min(100, Math.round((learned / declared) * 100)) : 0
  return (
    <span className="inline-flex min-w-24 flex-col gap-1">
      <span className="tabular">{children}</span>
      <span className="relative h-1 w-full overflow-hidden rounded-full bg-muted" aria-label={`${pct}% of declared`}>
        <span className={cn("absolute inset-y-0 left-0 rounded-full", pct <= 50 ? "bg-st-passed" : "bg-foreground/40")} style={{ width: `${pct}%` }} />
      </span>
    </span>
  )
}

function Row({ p, window }: { p: Profile; window?: number }) {
  const e = p.estimate
  const padded = p.active && (p.declared.cpus > 2 * e.cpus || p.declared.memory > 2 * e.memory)
  return (
    <tr data-profile={`${p.project}/${p.scope}`}>
      <td>
        <Link to="/projects/$name" params={{ name: p.project }} className="font-medium hover:underline">
          {p.project}
        </Link>
        <span className="px-0.5 text-faint">/</span>
        {p.scope}
        {p.command_hash && <span className="ml-1.5 font-mono text-2xs text-muted-foreground">#{p.command_hash}</span>}
      </td>
      <td className="text-right tabular">
        <Tooltip>
          <TooltipTrigger asChild>
            <span>
              {e.samples}
              {e.passed < e.samples && <span className="text-muted-foreground"> ({e.passed} passed)</span>}
              {(window ?? 0) > 0 && <span className="text-muted-foreground"> / {window}</span>}
            </span>
          </TooltipTrigger>
          <TooltipContent>
            {e.samples} measured {e.samples === 1 ? "run" : "runs"}, {e.passed} passed: memory learns from all, CPU and duration from passed runs; used from 3 passed
            {(window ?? 0) > 0 ? `; the last ${window} count (profile_window)` : ""}
          </TooltipContent>
        </Tooltip>
      </td>
      <td className="text-muted-foreground tabular">
        {formatCpus(p.declared.cpus)} CPU · {formatBytes(p.declared.memory)}
      </td>
      <td>
        <span className="flex gap-4">
          <Share learned={e.cpus} declared={p.declared.cpus}>
            {formatCpus(e.cpus)} CPU
          </Share>
          <Share learned={e.memory} declared={p.declared.memory}>
            {formatBytes(e.memory)}
          </Share>
        </span>
      </td>
      <td className="text-muted-foreground tabular">
        {formatDuration(e.duration_s * 1000)} <span className="text-faint">·</span> {formatDuration(e.duration_p90_s * 1000)}
      </td>
      <td className="tabular">
        <span className={cn(p.active ? "font-medium" : "text-muted-foreground")}>
          {formatCpus(p.sched_cost.cpus)} CPU · {formatBytes(p.sched_cost.memory)}
        </span>
        {!p.active && <span className="ml-1.5 text-2xs text-muted-foreground">declared, {e.passed} of 3 passed runs</span>}
        {padded && <span className="ml-1.5 rounded-[4px] bg-st-lost/12 px-1 text-2xs text-st-lost">declared over 2× measured</span>}
      </td>
    </tr>
  )
}

export function ProfilesPage() {
  const search = useSearch({ from: "/app/profiles" })
  const navigate = useNavigate({ from: "/profiles" })
  const profiles = useQuery(q.profiles())
  const settings = useQuery(q.settings())
  const all = profiles.data ?? []
  const projects = [...new Set(all.map((p) => p.project))].sort()
  const shown = search.project ? all.filter((p) => p.project === search.project) : all
  const window = settings.data?.profile_window
  return (
    <Page crumbs={[{ label: "Profiles" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <PageTitle
          title="Profiles"
          sub={
            window === -1
              ? "Learning is off (profile_window -1): jobs are scheduled at their declared cost."
              : `What each scope used in its last ${window ?? 20} measured runs, against what it declares. From 3 passed runs on, the scheduler counts the smaller of the two.`
          }
        >
          {projects.length > 1 && (
            <Tabs value={search.project ?? ""} onValueChange={(v) => navigate({ search: { project: v || undefined }, replace: true })}>
              <TabsList className="h-7">
                <TabsTrigger value="" className="px-2 text-xs">
                  All
                </TabsTrigger>
                {projects.map((p) => (
                  <TabsTrigger key={p} value={p} className="px-2 text-xs">
                    {p}
                  </TabsTrigger>
                ))}
              </TabsList>
            </Tabs>
          )}
        </PageTitle>
        {profiles.isError ? (
          <LoadError error={profiles.error} what="profiles" />
        ) : profiles.isPending ? (
          <Skeleton className="h-40 w-full rounded-lg" />
        ) : shown.length === 0 ? (
          <EmptyState icon={GaugeIcon} title="Nothing measured yet">
            <p className="max-w-md text-sm text-muted-foreground">
              Machines measure each job&apos;s CPU and memory while it runs. A scope gets a profile after its first successful run that lasted a few seconds.
            </p>
          </EmptyState>
        ) : (
          <DataTable
            label="Profiles"
            head={[
              "Scope",
              <span key="r" className="block text-right">Runs</span>,
              "Declared",
              "Learned (CPU p75 of run p95 · memory p90 × headroom)",
              "Duration (p75 · p90)",
              "Scheduled as",
            ]}
          >
            {shown.map((p) => (
              <Row key={`${p.project}/${p.scope}/${p.command_hash ?? ""}`} p={p} window={window} />
            ))}
          </DataTable>
        )}
        <p className="mt-4 text-xs text-muted-foreground">
          Bars show the learned cost as a share of the declared cost. Containers are still limited to the declared cost, so a job can always use what it declares; the scheduler only packs by what it learned.
        </p>
      </div>
    </Page>
  )
}
