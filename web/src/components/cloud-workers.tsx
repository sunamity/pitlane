import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { CloudIcon, MoreHorizontalIcon, PauseIcon, PlayIcon, SlidersHorizontalIcon } from "lucide-react"
import { toast } from "sonner"
import { CloudSettingsDialog, useCloudEnable } from "@/components/cloud-settings-dialog"
import { LoadMore } from "@/components/load-more"
import { DataTable } from "@/components/simple-table"
import { StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import * as api from "@/lib/api/client"
import type { CloudStatus, CloudWorker, Job, Machine } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatDuration, plural } from "@/lib/format"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

const live = (w: CloudWorker) => w.state !== "gone"
const ms = (s?: number) => (s ?? 0) * 1000
/** The worker's own part of its name: the server's prefix is the same on all of them. */
const shortName = (name: string) => name.split("-").pop() ?? name
const money = (n: number) => `$${n < 10 ? n.toFixed(2) : n.toFixed(0)}`
/** What it cost so far (or in all, once gone), by the list price per hour it was started at. */
const costOf = (w: CloudWorker, now: number) => ((w.gone_at ? Date.parse(w.gone_at) : now) - Date.parse(w.created_at)) / 3_600_000 * (w.cost_per_hour ?? 0)
/** A time of day, "00:17", in the viewer's zone. */
const clock = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
/** A lifetime to the minute: "45s", "15m", "2h 05m". */
const short = (ms: number) => (ms < 60_000 ? formatDuration(ms) : ms < 3_600_000 ? `${Math.floor(ms / 60_000)}m` : formatDuration(ms))
const kindName = (k: string) => (k === "ubicloud" ? "Ubicloud" : k)

function Dot({ className }: { className: string }) {
  return <span className={cn("size-1.5 shrink-0 rounded-full", className)} />
}

/** Marks an image build's VM, and the project of a prepared disk's build. */
function BakeTag({ w, className }: { w: CloudWorker; className: string }) {
  if (!w.bake) return null
  return (
    <span className={cn("text-muted-foreground", className)} data-cloud-bake>
      image build{w.warm && ` · ${w.warm}`}
    </span>
  )
}

function Figure({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="grid min-w-0 content-start gap-0.5">
      <span className="text-2xs text-muted-foreground">{label}</span>
      <span className="truncate text-sm tabular">{children}</span>
    </div>
  )
}

/** The cloud overflow settings and what the loop last decided, above the machines. */
export function CloudPanel({ st }: { st: CloudStatus }) {
  const { can } = useSession()
  const [settings, setSettings] = React.useState(false)
  const toggle = useCloudEnable()
  const providers = st.providers ?? []
  const ready = providers.length > 0 && providers.every((p) => p.credential_set)
  const workers = (st.workers ?? []).filter(live)
  const p = providers[0]
  const problems = [
    st.last_error && `The last pass failed: ${st.last_error}`,
    ...providers.flatMap((p) => [
      p.bake_error && `${p.name}: ${p.bake ?? "image build failed"}: ${p.bake_error}`,
      ...(p.warm ?? []).flatMap((d) => [
        d.build_error && `${p.name}: prepared disk of ${d.project}: ${d.build}: ${d.build_error}`,
        d.list_error && `${p.name}: prepared disk of ${d.project}: listing: ${d.list_error}`,
      ]),
      p.last_error && `${p.name}: ${p.last_error}`,
    ]),
    ...(st.notes ?? []),
  ].filter((x): x is string => !!x)
  const image = p?.image ? `${p.image.split("@").pop()} built` : p?.bake?.startsWith("baking") ? "building…" : "installs at boot"
  return (
    <section aria-label="Cloud overflow" className="mb-3 rounded-lg border bg-card" data-cloud-panel>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3">
        <span className="flex size-8 items-center justify-center rounded-md border bg-subtle text-brand">
          <CloudIcon className="size-4" />
        </span>
        <div className="grid min-w-0 flex-1">
          <span className="text-sm font-medium">Cloud overflow</span>
          <span className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
            <Dot className={st.enabled ? "bg-st-passed" : "bg-st-neutral"} />
            <span className="text-foreground/90">{st.enabled ? "On" : workers.length > 0 ? "Off · winding down" : "Off"}</span>
            {providers.map((p) => (
              <span key={p.name}>
                · {kindName(p.kind)}
                {p.region ? ` ${p.region}` : ""} · {p.credential_set === false ? <span className="text-st-failed">no credential</span> : "credential set"}
              </span>
            ))}
            {providers.length === 0 && <span>· not set up</span>}
          </span>
        </div>
        {can("admin") && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label="Actions for cloud overflow" data-cloud-menu>
                <MoreHorizontalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-64">
              {st.enabled ? (
                <DropdownMenuItem disabled={toggle.isPending} onSelect={() => toggle.mutate(false)}>
                  <PauseIcon />
                  <span className="grid">
                    Turn off<span className="text-2xs text-muted-foreground">Start no workers; delete the ones there are</span>
                  </span>
                </DropdownMenuItem>
              ) : (
                <DropdownMenuItem disabled={toggle.isPending} onSelect={() => (ready ? toggle.mutate(true) : setSettings(true))}>
                  <PlayIcon />
                  <span className="grid">
                    Turn on<span className="text-2xs text-muted-foreground">{ready ? "Start workers when jobs wait too long" : "Set up the Ubicloud account first"}</span>
                  </span>
                </DropdownMenuItem>
              )}
              <DropdownMenuSeparator />
              <DropdownMenuItem onSelect={() => setSettings(true)}>
                <SlidersHorizontalIcon />
                <span className="grid">
                  Edit settings…<span className="text-2xs text-muted-foreground">When workers start, how many, idle removal</span>
                </span>
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </div>
      <CloudSettingsDialog open={settings} onOpenChange={setSettings} offered={p?.offered} />
      <div className="grid grid-cols-2 gap-x-4 gap-y-2 px-4 pb-3 sm:grid-cols-5">
        <Figure label="Starts when the wait is over">{st.wait_exceeds ?? "1h"}</Figure>
        <Figure label="Workers">
          {workers.length} of {st.max_workers ?? "–"}
          {p?.max_cpus ? (
            <span className="text-muted-foreground">
              {" "}
              · {Math.round(p.cpus ?? 0)}/{p.max_cpus} vCPU
            </span>
          ) : null}
        </Figure>
        <Figure label="Removed when idle for">{p?.idle_timeout ?? "1m"}</Figure>
        <Figure label="Largest size">{p?.sizes?.length ? p.sizes[p.sizes.length - 1].name : "–"}</Figure>
        <Figure label="Image">{image}</Figure>
      </div>
      {problems.map((t) => (
        <div key={t} className="flex items-start gap-1.5 px-4 pb-2 text-xs text-muted-foreground" data-cloud-problem>
          <Dot className="mt-[5px] bg-st-failed" />
          <span className="min-w-0 break-words text-foreground">{t}</span>
        </div>
      ))}
      {st.decision && (
        <div className="flex flex-wrap items-baseline gap-x-2.5 gap-y-0.5 rounded-b-lg border-t bg-subtle px-4 py-2 text-xs" data-cloud-decision>
          {st.decided_at && <span className="text-muted-foreground tabular" title="The last decision of the cloud loop">{clock(st.decided_at)}</span>}
          <span className="min-w-0 flex-1 break-words">{st.decision}</span>
          {(st.workers ?? []).some((w) => !live(w)) && (
            <a href="#cloud-history" className="text-brand hover:underline">
              History
            </a>
          )}
        </div>
      )}
    </section>
  )
}

/** Why it was started: the jobs, and how long they would have waited for the org's own machines. */
function Why({ w, limit, jobs }: { w: CloudWorker; limit?: string; jobs: Map<string, Job> }) {
  const ids = w.jobs ?? []
  if (ids.length === 0) return w.reason ? <span className="text-xs text-muted-foreground">{w.reason}</span> : null
  return (
    <div className="grid gap-0.5 text-xs">
      <span>
        For {plural(ids.length, "job")}{" "}
        {w.wait_s ? (
          <>
            waiting <span className="tabular">{formatDuration(ms(w.wait_s))}</span> <span className="text-muted-foreground">(limit {limit ?? "1h"})</span>
          </>
        ) : (
          <span className="text-muted-foreground">none of your machines can run</span>
        )}
      </span>
      <span className="flex flex-wrap gap-x-2 text-muted-foreground">
        {ids.slice(0, 4).map((id) => {
          const j = jobs.get(id)
          return (
            <Link key={id} to="/jobs/$id" params={{ id }} className="truncate text-brand hover:underline">
              {j ? `${j.project}/${j.scope}` : id}
            </Link>
          )
        })}
        {ids.length > 4 && <span>+{ids.length - 4}</span>}
      </span>
    </div>
  )
}

function Step({ done, label, at }: { done: boolean; label: string; at?: string }) {
  return (
    <li className="grid gap-1">
      <span className={cn("h-[3px] rounded-full", done ? "bg-brand" : "bg-meter-track")} />
      <span className={cn("text-2xs", done ? "text-foreground/90" : "text-muted-foreground")}>
        {label}
        {at && <span className="tabular"> {at}</span>}
      </span>
    </li>
  )
}

/** One live cloud worker: booting (before it joins), working, idle with its countdown, or draining. */
export function CloudWorkerCard({ w, m, running, limit, jobs, now }: { w: CloudWorker; m?: Machine; running: Job[]; limit?: string; jobs: Map<string, Job>; now: number }) {
  const qc = useQueryClient()
  const { can } = useSession()
  // Busy by its machine's own job list (the jobs query may be loading or cut short).
  const jobCount = Math.max(m?.jobs?.length ?? 0, running.length)
  const busy = jobCount > 0
  const [confirming, setConfirming] = React.useState(false)
  const remove = useMutation({
    mutationFn: (force: boolean) => api.cloudWorkerRemove(w.name, force),
    onSuccess: (st, force) => {
      setConfirming(false)
      void qc.invalidateQueries({ queryKey: ["machines"] })
      const failed = st.workers?.find((x) => x.name === w.name && x.state === "draining")?.last_error
      if (failed) {
        toast.error(`${shortName(w.name)} is not deleted yet`, { description: `${failed}. It stays drained and the server retries.` })
        return
      }
      if (w.bake) {
        toast(`Stopping the image build ${shortName(w.name)}`, { description: "Its VM is deleted once the build has stopped." })
        return
      }
      const drains = busy && !force
      toast(`${drains ? "Draining" : "Deleting"} ${shortName(w.name)}`, {
        description: drains ? "It takes no new job and is deleted once its jobs end." : force ? "Its VM is deleted; its jobs go back to the queue." : "Its VM is deleted.",
      })
    },
    onError: (e) => toastError(e, "Remove failed"),
  })
  const booting = w.state === "creating" || w.state === "starting"
  const building = !!w.bake && (booting || (!!w.warm && w.state === "joined")) // a prepared disk's VM runs its job joined
  const idleFor = w.idle_since && running.length === 0 ? now - Date.parse(w.idle_since) : 0
  const removeIn = w.remove_at ? Date.parse(w.remove_at) - now : undefined
  const state = building ? (
    <>
      <Dot className="bg-st-lost" />
      Building · <span className="tabular">{formatDuration(now - Date.parse(w.created_at))}</span>
    </>
  ) : booting ? (
    <>
      <Dot className="bg-st-lost" />
      Starting · <span className="tabular">{formatDuration(now - Date.parse(w.created_at))}</span>
    </>
  ) : w.state === "draining" ? (
    <>
      <Dot className="bg-st-lost" />
      Draining
    </>
  ) : busy ? (
    <>
      <Dot className="bg-st-passed" />
      Running {plural(jobCount, "job")}
    </>
  ) : (
    <>
      <Dot className="bg-st-neutral" />
      Idle · <span className="tabular">{formatDuration(idleFor)}</span>
    </>
  )
  return (
    <article data-cloud-worker={w.name} className={cn("grid content-start gap-3 rounded-lg border bg-card p-4", booting && "border-dashed")}>
      <div className="flex items-center justify-between gap-2">
        <span className="flex min-w-0 items-baseline gap-2">
          <span className="font-mono text-sm font-medium" title={w.name}>
            {shortName(w.name)}
          </span>
          <BakeTag w={w} className="text-xs" />
        </span>
        <span className="flex items-center gap-1.5 text-xs">{state}</span>
      </div>
      <span className="text-xs text-muted-foreground">
        {kindName(w.provider)} · <span className="font-mono text-2xs">{w.size}</span>
        {w.cost_per_hour ? <span className="tabular"> · ${w.cost_per_hour.toFixed(2)}/h</span> : null}
        {!w.bake && <span data-cloud-image> · {bootImage(w)}</span>}
      </span>
      {building ? (
        <dl className="grid grid-cols-3 gap-1.5">
          <Figure label="Up · cost">
            {short(now - Date.parse(w.created_at))} · {money(costOf(w, now))}
          </Figure>
        </dl>
      ) : booting ? (
        <ol className="grid grid-cols-3 gap-1.5">
          <Step done={w.state === "starting"} label="VM created" />
          <Step done={false} label="Joined" />
          <Step done={false} label="First job" />
        </ol>
      ) : (
        <dl className="grid grid-cols-3 gap-1.5">
          <Figure label="Boot">{w.boot_s ? formatDuration(ms(w.boot_s)) : "–"}</Figure>
          <Figure label="First job">{w.first_lease_s ? formatDuration(ms(w.first_lease_s)) : "–"}</Figure>
          <Figure label="Up · cost">
            {short(now - Date.parse(w.created_at))} · {money(costOf(w, now))}
          </Figure>
        </dl>
      )}
      <div className="grid gap-2 border-t pt-2.5">
        <Why w={w} limit={limit} jobs={jobs} />
        {running.map((j) => (
          <Link key={j.id} to="/jobs/$id" params={{ id: j.id }} className="flex items-center gap-2 text-xs hover:underline">
            <StatusIcon state={j.state} />
            <span className="truncate">
              {j.project}/{j.scope}
            </span>
            <span className="ml-auto text-muted-foreground tabular">{formatDuration(now - Date.parse(j.started_at!))}</span>
          </Link>
        ))}
      </div>
      {building ? (
        <span className="text-xs text-muted-foreground">Builds the image that workers boot from; it takes no job and is deleted when the build ends</span>
      ) : booting ? (
        <span className="text-xs text-muted-foreground">{removeIn != null ? <>Given up at <span className="tabular">{clock(w.remove_at!)}</span> if it has not joined</> : "Waiting for it to join"}</span>
      ) : w.state === "draining" ? (
        w.last_error ? (
          <span className="text-xs text-st-failed" title={w.last_error}>
            Not deleted yet, still billed: {w.last_error}. Retried each pass.
          </span>
        ) : w.held_until ? (
          <span className="text-xs text-muted-foreground">
            Keeps its slot until <span className="tabular">{clock(w.held_until)}</span>: the provider never confirmed its VM, which may still appear
          </span>
        ) : (
          <span className="text-xs text-muted-foreground">
            {w.bake ? "Gone once the provider confirms the delete" : "Gone once its jobs end and the provider confirms the delete"}
            {w.reason ? ` (${w.reason})` : ""}
          </span>
        )
      ) : running.length > 0 || !m?.online ? (
        <span className="text-xs text-muted-foreground">{m && !m.online ? "Its agent is offline" : "The idle countdown starts when its jobs end"}</span>
      ) : (
        removeIn != null && (
          <div className="grid gap-1.5" data-idle-countdown>
            <div className="flex justify-between gap-2 text-xs">
              <span>
                Removed in <span className="tabular">{formatDuration(Math.max(0, removeIn))}</span> if no job comes
              </span>
            </div>
            <span className="flex h-1 overflow-hidden rounded-full bg-meter-track">
              <span className="rounded-full bg-st-lost" style={{ width: `${Math.min(100, (idleFor / Math.max(1, idleFor + Math.max(0, removeIn))) * 100)}%` }} />
            </span>
          </div>
        )
      )}
      {can("operate") && building && (
        <div>
          <Button size="sm" variant="outline" disabled={remove.isPending} onClick={() => remove.mutate(false)}>
            Stop build
          </Button>
        </div>
      )}
      {can("operate") && !booting && w.state !== "draining" && !busy && (
        <div>
          <Button size="sm" variant="outline" disabled={remove.isPending} onClick={() => remove.mutate(false)}>
            Remove now
          </Button>
        </div>
      )}
      {can("operate") && !booting && busy && (
        <div className="flex flex-wrap items-center gap-2">
          {!confirming ? (
            <Button size="sm" variant="outline" onClick={() => setConfirming(true)}>
              Remove…
            </Button>
          ) : (
            <>
              {w.state !== "draining" && (
                <Button size="sm" variant="outline" disabled={remove.isPending} onClick={() => remove.mutate(false)}>
                  After its jobs
                </Button>
              )}
              <Button size="sm" variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate(true)}>
                Now, requeue {plural(jobCount, "job")}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
            </>
          )}
        </div>
      )}
    </article>
  )
}

/** What a worker booted from, as `pitlane cloud` says it: a project's prepared disk, the release image, or the stock image (it installs at boot). */
function bootImage(w: CloudWorker) {
  if (w.bake) return "–"
  if (w.warm) return `prepared ${w.warm}`
  return w.image ? "release" : "stock"
}

/** Workers and image builds removed in the last 7 days: how long each ran, what it cost and why it went. */
export function RemovedWorkers({ ws, total, cost, now, loadMore, loadingMore }: {
  /** The newest of them; total and cost cover all. */
  ws: CloudWorker[]
  total: number
  cost: number
  now: number
  loadMore: () => void
  loadingMore: boolean
}) {
  if (ws.length === 0) return null
  return (
    <section id="cloud-history" aria-label="Removed cloud workers" className="mt-4 grid gap-2">
      <h2 className="text-xs font-medium text-muted-foreground">
        Removed · last 7 days · <span className="tabular">{total}</span> · <span className="tabular">{money(cost)}</span>
      </h2>
      <DataTable label="Removed cloud workers" head={["Worker", "Size", "Image", "Boot", "Up", "Cost", "Why removed"]}>
        {ws.map((w) => (
          <tr key={w.name}>
            <td className="font-mono text-xs" title={w.name}>
              {shortName(w.name)}
              <BakeTag w={w} className="ml-2 font-sans" />
            </td>
            <td className="font-mono text-xs">{w.size}</td>
            <td className="text-xs text-muted-foreground" data-cloud-image>
              {bootImage(w)}
            </td>
            <td className="text-muted-foreground tabular">{w.boot_s ? formatDuration(ms(w.boot_s)) : "–"}</td>
            <td className="tabular">{short((w.gone_at ? Date.parse(w.gone_at) : now) - Date.parse(w.created_at))}</td>
            <td className="tabular">{money(costOf(w, now))}</td>
            <td
              className={cn("max-w-[22rem] truncate", w.boot_s || (w.bake && !w.reason?.startsWith("image build failed")) ? "text-muted-foreground" : "text-st-failed")}
              title={w.reason}
            >
              {w.reason}
            </td>
          </tr>
        ))}
      </DataTable>
      {ws.length < total && <LoadMore list={{ loadMore, loadingMore }} shown={ws.length} className="border-b-0 px-0 py-0 md:px-0" />}
      <p className="text-xs text-muted-foreground">Costs are estimates from the list price; the provider's invoice is what counts.</p>
    </section>
  )
}
