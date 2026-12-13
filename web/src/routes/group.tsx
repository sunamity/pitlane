import { Link, useParams } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { BanIcon, RotateCcwIcon } from "lucide-react"
import { JobName, ScopeName } from "@/components/job-name"
import { Page } from "@/components/shell"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import { isFinal } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatDuration } from "@/lib/format"
import { useSession } from "@/lib/session"

/** One run of a sharded scope: its shards, each linking to its job (log, outputs, details). */
export function GroupPage() {
  const { id } = useParams({ from: "/app/groups/$id" })
  const now = useNow()
  const qc = useQueryClient()
  const { can } = useSession()
  const group = useQuery({ ...q.group(id), refetchInterval: (qq) => (qq.state.data && !isFinal(qq.state.data.state) ? 30_000 : false) })
  const refresh = () => qc.invalidateQueries({ queryKey: ["group", id] })
  const cancel = useMutation({ mutationFn: () => api.groupsCancel(id), onSuccess: refresh, onError: (e) => toastError(e, "Cancel failed") })
  const retry = useMutation({ mutationFn: (shard?: number) => api.groupsRetry(id, shard), onSuccess: refresh, onError: (e) => toastError(e, "Retry failed") })
  const g = group.data
  const crumbs = [{ label: "Queue", to: "/" }, { label: g ? `${g.project}/${g.scope}` : "…" }, { label: <span className="font-mono text-xs">{id}</span> }]

  if (group.isError) {
    return (
      <Page crumbs={[{ label: "Queue", to: "/" }, { label: id }]}>
        <div className="flex flex-col items-center gap-2 py-24 text-center">
          <p className="text-sm font-medium">Run not found</p>
          <p className="text-sm text-muted-foreground">Finished runs are deleted after the retention period.</p>
          <Button asChild variant="outline" size="sm">
            <Link to="/">Back to the queue</Link>
          </Button>
        </div>
      </Page>
    )
  }
  if (!g) {
    return (
      <Page crumbs={crumbs}>
        <div className="space-y-3 p-6">
          <Skeleton className="h-6 w-64" />
          <Skeleton className="h-40 w-full" />
        </div>
      </Page>
    )
  }
  const jobs = g.jobs ?? []
  const counts = Object.entries(g.counts ?? {}).filter(([, n]) => n > 0)
  const final = isFinal(g.state)
  const unpassed = jobs.some((j) => isFinal(j.state) && j.state !== "passed")
  return (
    <Page crumbs={crumbs}>
      <div className="border-b px-4 pt-4 pb-3.5 md:px-6">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:gap-4">
          <div className="min-w-0 flex-1 space-y-1.5">
            <div className="flex min-w-0 items-start gap-2.5">
              <StatusIcon state={g.state} size={16} className="mt-[5px] self-start" />
              <h1 className="line-clamp-2 min-w-0 text-lg font-semibold tracking-[-0.01em] text-pretty wrap-anywhere">{g.title || <ScopeName job={g} />}</h1>
              <span className="mt-[3px] shrink-0 rounded-[5px] border px-1.5 py-px text-2xs font-medium text-muted-foreground">{stateLabel(g.state)}</span>
            </div>
            <p className="text-xs text-muted-foreground" data-group-counts>
              {g.shards} shards{counts.length > 0 && ` · ${counts.map(([s, n]) => `${n} ${s}`).join(", ")}`}
            </p>
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            {final && unpassed && can("submit") && (
              <Button variant="outline" size="sm" onClick={() => retry.mutate(undefined)} disabled={retry.isPending} className="shadow-none">
                <RotateCcwIcon /> Retry failed
              </Button>
            )}
            {!final && can("submit") && (
              <Button variant="outline" size="sm" onClick={() => cancel.mutate()} disabled={cancel.isPending} className="shadow-none">
                <BanIcon /> Cancel
              </Button>
            )}
          </div>
        </div>
      </div>
      <div className="p-4 md:p-6">
        <table className="w-full text-sm" data-shards>
          <thead>
            <tr className="text-left text-xs text-muted-foreground">
              <th className="pb-2 font-medium">Shard</th>
              <th className="pb-2 font-medium">State</th>
              <th className="hidden pb-2 font-medium sm:table-cell">Machine</th>
              <th className="pb-2 text-right font-medium">Time</th>
            </tr>
          </thead>
          <tbody>
            {jobs.map((j) => {
              const dur = j.started_at ? (j.finished_at ? Date.parse(j.finished_at) : now) - Date.parse(j.started_at) : undefined
              return (
                <tr key={j.id} className="border-t" data-shard={j.shard}>
                  <td className="py-2">
                    <Link to="/jobs/$id" params={{ id: j.id }} className="inline-flex items-center gap-2 hover:underline">
                      <StatusIcon state={j.state} />
                      <JobName job={{ ...j, title: undefined }} />
                    </Link>
                  </td>
                  <td className="py-2 text-muted-foreground">
                    {stateLabel(j.state)}
                    {j.state === "queued" && j.wait_reason ? ` · ${j.wait_reason}` : ""}
                    {j.cached_from ? " · cached" : ""}
                    {isFinal(j.state) && j.exit_code != null && j.exit_code !== 0 ? ` · exit ${j.exit_code}` : ""}
                  </td>
                  <td className="hidden py-2 text-muted-foreground sm:table-cell">{j.machine ?? ""}</td>
                  <td className="py-2 text-right tabular-nums text-muted-foreground">{dur !== undefined ? formatDuration(dur) : ""}</td>
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </Page>
  )
}
