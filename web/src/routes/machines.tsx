import * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { CopyIcon, LaptopIcon, MoreHorizontalIcon, PauseIcon, PlayIcon, PlusIcon, ServerIcon, SlidersHorizontalIcon, Trash2Icon, LogOutIcon } from "lucide-react"
import { toast } from "sonner"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { AddMachineDialog } from "@/components/add-machine-dialog"
import { CloudPanel, CloudWorkerCard, RemovedWorkers } from "@/components/cloud-workers"
import { MachineBudgetDialog } from "@/components/machine-budget-dialog"
import { PendingRequests } from "@/components/pending-requests"
import { EmptyState, LoadError } from "@/components/load-error"
import { LabelChip, Labels, useCopy } from "@/components/bits"
import { Page } from "@/components/shell"
import { StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { q, REMOVED_PAGE } from "@/lib/api/queries"
import { jobTotal, parseSize, type HostStats, type Job, type Machine, type MachineUpgrade } from "@/lib/api/types"
import { budgetText, plural, formatAgo, formatBytes, formatCpus, formatDateTime, formatDiskGiB, formatDuration, formatGiB } from "@/lib/format"
import { heldMachines } from "@/lib/queue"
import { jobLabel } from "@/components/job-name"
import { toastError } from "@/lib/errors"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

const STATE_TEXT: Record<string, string> = { active: "Active", draining: "Draining", paused: "Paused" }

function MachineState({ m }: { m: Machine }) {
  const dot = !m.online ? "border border-st-neutral bg-transparent" : m.state === "active" ? "bg-st-passed" : m.state === "draining" ? "bg-st-lost" : "bg-st-neutral"
  return (
    <span className="inline-flex items-center gap-1.5 text-xs">
      <span className={cn("size-1.5 rounded-full", dot)} />
      <span className={cn(m.online ? "text-foreground/90" : "text-muted-foreground")}>{STATE_TEXT[m.state] ?? m.state}</span>
      {!m.online && <span className="text-muted-foreground">· offline</span>}
    </span>
  )
}

type Segment = { id: string; value: number; title: string }

const gib = (bytes: number) => bytes / 1024 ** 3
const pct = (p: number) => `${Math.round(p)}%`

/** One thin bar with its label and value: a single fill, or one segment per running job (2px apart). Calm colour even when full; a tone only for a disk running out. */
function Bar({ label, aria, value, total, children, segments, tone, title }: { label: string; aria: string; value: number; total: number; children: React.ReactNode; segments?: Segment[]; tone?: Machine["disk_state"]; title?: string }) {
  const width = (v: number) => `${total > 0 ? Math.min(100, Math.max(0, (v / total) * 100)) : 0}%`
  return (
    <div className="grid grid-cols-[3.25rem_minmax(0,1fr)_auto] items-center gap-x-2.5 text-xs">
      <span className="text-muted-foreground">{label}</span>
      <div className="flex h-1 gap-[2px] overflow-hidden rounded-full bg-meter-track" role="meter" aria-label={aria} aria-valuemin={0} aria-valuemax={total} aria-valuenow={value}>
        {segments ? (
          segments.map((s) => (
            <Tooltip key={s.id}>
              <TooltipTrigger asChild>
                <span className="h-full bg-meter first:rounded-l-full last:rounded-r-full hover:opacity-80" style={{ width: width(s.value) }} />
              </TooltipTrigger>
              <TooltipContent>{s.title}</TooltipContent>
            </Tooltip>
          ))
        ) : (
          <span className={cn("h-full rounded-full", tone === "critical" ? "bg-st-failed" : tone === "low" ? "bg-st-lost" : "bg-meter")} style={{ width: width(value) }} />
        )}
      </div>
      <span className="min-w-[5.5rem] text-right tabular text-muted-foreground" title={title}>
        {children}
      </span>
    </div>
  )
}

/** A panel of the card: a caption with a note on the right, then its bars. */
function Panel({ title, note, className, children, ...rest }: { title: string; note?: React.ReactNode; className?: string; children: React.ReactNode } & React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div className={cn("grid content-start gap-1.5", className)} {...rest}>
      <div className="flex items-baseline justify-between gap-3 text-2xs text-muted-foreground">
        <span className="font-medium text-foreground/80">{title}</span>
        {note && <span className="truncate tabular">{note}</span>}
      </div>
      {children}
    </div>
  )
}

/** Fresh host numbers, or nothing: a stale sample no longer describes the machine. */
const freshHost = (m: Machine): HostStats | undefined => (m.host && !m.host.stale ? m.host : undefined)

/** What the host does beyond what Pitlane's jobs reserve there: a lower bound, so it never blames other work falsely. Memory only when jobs run on the host itself (not in a macOS VM). */
function outsideWork(m: Machine): { cpu?: number; mem?: number } {
  const h = freshHost(m)
  if (!h) return {}
  const out: { cpu?: number; mem?: number } = {}
  const reservedCpu = m.budget.cpus - m.free_cpus
  if (h.cpu_percent != null && h.cpus) {
    const cpu = h.cpu_percent - (reservedCpu / h.cpus) * 100
    if (cpu >= 25) out.cpu = cpu
  }
  if (h.mem_used != null && h.mem_total && !h.runtime_mem_total) {
    const mem = h.mem_used - (parseSize(m.budget.memory) - m.free_memory)
    if (mem >= 0.15 * h.mem_total) out.mem = mem
  }
  return out
}

function HostPanel({ m, now, className }: { m: Machine; now: number; className?: string }) {
  const h = m.host
  if (!h) {
    return (
      <Panel title="Host" data-host="none" className={className}>
        <p className="text-xs text-muted-foreground">{m.online ? "No host stats yet (older agents send none)" : "No host stats"}</p>
      </Panel>
    )
  }
  const loads = [h.load1, h.load5, h.load15]
  const note = h.stale ? `no recent stats · ${formatAgo(h.sampled_at, now)}` : loads.every((l) => l != null) ? `load ${loads.map((l) => l!.toFixed(1)).join("  ")}` : undefined
  return (
    <Panel title="Host" note={note} data-host={h.stale ? "stale" : "fresh"} className={cn(className, h.stale && "[&>*:not(:first-child)]:opacity-50")}>
      <Bar label="CPU" aria={`${m.name} host CPU`} value={h.cpu_percent ?? 0} total={100}>
        {h.cpu_percent != null ? <span className="text-foreground">{pct(h.cpu_percent)}</span> : "–"}
        {h.cpus ? <span> of {h.cpus}</span> : null}
      </Bar>
      <Bar label="Memory" aria={`${m.name} host memory`} value={h.mem_used ?? 0} total={h.mem_total ?? 0}>
        {h.mem_used != null && h.mem_total ? (
          <>
            <span className="text-foreground">{formatGiB(h.mem_used)}</span> / {Math.round(gib(h.mem_total))} GiB
          </>
        ) : (
          "–"
        )}
      </Bar>
      {h.disk_total && h.disk_free != null ? (
        <Bar
          label={h.host_disk_total ? "Docker" : "Disk"}
          aria={`${m.name} disk for jobs`}
          value={gib(h.disk_total - h.disk_free)}
          total={gib(h.disk_total)}
          tone={m.disk_state}
          title={`The disk jobs fill${h.host_disk_total ? " (the container runtime's VM)" : ""}: ${formatDiskGiB(h.disk_free)} of ${formatDiskGiB(h.disk_total)} GiB free`}
        >
          <span className={cn(m.disk_state === "critical" ? "text-st-failed" : m.disk_state === "low" ? "text-st-lost" : "text-foreground")}>{formatDiskGiB(h.disk_free)}</span> GiB free
        </Bar>
      ) : null}
      {h.host_disk_total && h.host_disk_free != null ? (
        <Bar
          label={h.host_disk_name ?? hostDiskLabel(m.platform)}
          aria={`${m.name} host disk`}
          value={gib(h.host_disk_total - h.host_disk_free)}
          total={gib(h.host_disk_total)}
          title={`${h.host_disk_name === "Windows" ? "The Windows drive WSL keeps its disk on (it caps the disk jobs fill)" : "This machine's own disk"}: ${formatDiskGiB(h.host_disk_free)} of ${formatDiskGiB(h.host_disk_total)} GiB free`}
        >
          <span className="text-foreground">{formatDiskGiB(h.host_disk_free)}</span> GiB free
        </Bar>
      ) : null}
      {h.runtime_mem_total ? (
        <p className="text-2xs text-muted-foreground tabular" data-host-vm>
          Jobs run in a VM: {h.runtime_cpus ? `${h.runtime_cpus} CPU · ` : ""}
          {formatGiB(h.runtime_mem_total)} GiB
        </p>
      ) : null}
    </Panel>
  )
}

/** The host's own disk, beside the disk of the VM jobs run in. */
const hostDiskLabel = (platform: string) => (platform.startsWith("darwin") ? "Mac" : platform.startsWith("windows") ? "PC" : "Host")

/** The disk jobs fill running out (Settings: min_free_disk): a line under the name, like the owner's. */
function DiskLine({ m }: { m: Machine }) {
  const free = m.host?.disk_free
  if (!m.online || !m.disk_state || free == null || !m.min_free_disk) return null
  const critical = m.disk_state === "critical"
  return (
    <div className="flex items-center gap-1.5 pt-0.5 text-xs text-muted-foreground" data-disk={m.disk_state}>
      <span className={cn("size-1.5 shrink-0 rounded-full", critical ? "bg-st-failed" : "bg-st-lost")} />
      <span>
        {critical ? "Disk full for jobs" : "Disk low for jobs"}: <span className="text-foreground tabular">{formatDiskGiB(free)} GiB</span> free
        {critical ? `, needs ${formatDiskGiB(m.min_free_disk)} GiB; no new jobs` : `; no new jobs below ${formatDiskGiB(m.min_free_disk)} GiB`}
      </span>
    </div>
  )
}

/** Its container runtime does not answer its agent: a line under the name, like the disk's. */
function HealthLine({ m }: { m: Machine }) {
  if (!m.online || !m.unhealthy) return null
  return (
    <div className="flex items-start gap-1.5 pt-0.5 text-xs text-muted-foreground" data-unhealthy>
      <span className="mt-[5px] size-1.5 shrink-0 rounded-full bg-st-failed" />
      <span className="min-w-0 break-words">
        Unhealthy: <span className="text-foreground">{m.unhealthy}</span>; takes no jobs until it answers
      </span>
    </div>
  )
}

/** Kept from jobs after infrastructure errors in a row, until a trial job's command starts or someone resumes it. */
function QuarantineLine({ m, now }: { m: Machine; now: number }) {
  const q = m.quarantine
  if (!q) return null
  const left = Date.parse(q.until) - now
  return (
    <div className="flex items-start gap-1.5 pt-0.5 text-xs text-muted-foreground" data-quarantine={q.trial ? "trial" : "waiting"}>
      <span className="mt-[5px] size-1.5 shrink-0 rounded-full bg-st-failed" />
      <span className="min-w-0 break-words">
        Quarantined after {m.infra_errors ?? 0} infrastructure errors in a row: <span className="text-foreground">{q.reason}</span>
        {q.trial || left <= 0 ? "; its next job is a trial" : `; a trial job in ${formatDuration(left)}`}
      </span>
    </div>
  )
}

const STATE_VERB: Record<string, string> = { active: "Resumed", draining: "Drained", paused: "Paused" }

function MachineMenu({ m }: { m: Machine }) {
  const qc = useQueryClient()
  const { copy } = useCopy()
  const { can } = useSession()
  const [removing, setRemoving] = React.useState(false)
  const [editing, setEditing] = React.useState(false)
  const act = useMutation({
    mutationFn: (op: "drain" | "pause" | "resume") => ({ drain: api.machinesDrain, pause: api.machinesPause, resume: api.machinesResume })[op](m.name),
    onSuccess: (r, op) => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(op === "resume" && m.quarantine && m.state === "active" ? `${m.name} is out of quarantine` : `${m.name} is ${(STATE_TEXT[r.state] ?? r.state).toLowerCase()}`)
    },
    onError: (e) => toastError(e),
  })
  const remove = useMutation({
    mutationFn: () => api.machinesRemove(m.name),
    onSuccess: () => {
      void qc.invalidateQueries()
      toast(`Removed ${m.name}`, { description: "Its token is revoked; its running jobs were requeued." })
    },
    onError: (e) => toastError(e, "Remove failed"),
  })
  if (!can("operate")) return <span className="size-7" />
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label={`Actions for ${m.name}`}>
            <MoreHorizontalIcon />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-64">
          {m.state !== "active" ? (
            <DropdownMenuItem onSelect={() => act.mutate("resume")}>
              <PlayIcon /> Resume
            </DropdownMenuItem>
          ) : (
            <>
              {m.quarantine && (
                <DropdownMenuItem onSelect={() => act.mutate("resume")}>
                  <PlayIcon />
                  <span className="grid">
                    Lift quarantine<span className="text-2xs text-muted-foreground">Take jobs again now, without a trial</span>
                  </span>
                </DropdownMenuItem>
              )}
              <DropdownMenuItem onSelect={() => act.mutate("drain")}>
                <LogOutIcon />
                <span className="grid">
                  Drain<span className="text-2xs text-muted-foreground">Finish running jobs, take no new ones</span>
                </span>
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => act.mutate("pause")}>
                <PauseIcon />
                <span className="grid">
                  Pause<span className="text-2xs text-muted-foreground">Take no new jobs for now</span>
                </span>
              </DropdownMenuItem>
            </>
          )}
          <DropdownMenuItem onSelect={() => copy(m.name, "Machine name copied")}>
            <CopyIcon /> Copy name
          </DropdownMenuItem>
          {can("admin") && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuItem onSelect={() => setEditing(true)}>
                <SlidersHorizontalIcon />
                <span className="grid">
                  Edit budget…<span className="text-2xs text-muted-foreground">CPU, memory and concurrent jobs</span>
                </span>
              </DropdownMenuItem>
              <DropdownMenuItem variant="destructive" onSelect={() => setRemoving(true)}>
                <Trash2Icon /> Remove…
              </DropdownMenuItem>
            </>
          )}
        </DropdownMenuContent>
      </DropdownMenu>
      <MachineBudgetDialog m={editing ? m : null} onOpenChange={(o) => !o && setEditing(false)} />
      <AlertDialog open={removing} onOpenChange={setRemoving}>
        <AlertDialogContent className="sm:max-w-md">
          <AlertDialogHeader>
            <AlertDialogTitle className="text-base">Remove {m.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              Pitlane forgets the machine and revokes its token. {(m.jobs ?? []).length > 0 ? `Its ${(m.jobs ?? []).length} running job(s) go back to the queue.` : ""} To add it again it needs a new join code.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel size="sm">Keep it</AlertDialogCancel>
            <AlertDialogAction size="sm" variant="destructive" onClick={() => remove.mutate()}>
              Remove machine
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}

function JobLine({ job: j, now }: { job: Job; now: number }) {
  const t = jobTotal(j.spec)
  return (
    <Link
      to="/jobs/$id"
      params={{ id: j.id }}
      className="grid h-8 grid-cols-[14px_minmax(0,1fr)_auto] items-center gap-2.5 rounded-md px-2 text-sm hover:bg-hover sm:grid-cols-[14px_minmax(0,1fr)_minmax(0,auto)_112px_56px]"
    >
      <StatusIcon state={j.state} />
      <span className="truncate">
        {j.title ? (
          <>
            <span className="font-medium">{j.title}</span>
            <span className="ml-2 text-xs text-muted-foreground">
              {j.project}/{j.scope}
            </span>
          </>
        ) : (
          <>
            <span className="font-medium">{j.project}</span>
            <span className="px-0.5 text-faint">/</span>
            {j.scope}
          </>
        )}
        {j.cancel_requested && <span className="ml-2 text-xs text-st-failed">stopping</span>}
      </span>
      <span className="hidden min-w-0 sm:flex">
        <Labels labels={j.labels} max={2} skip={["requester"]} />
      </span>
      <span
        className="hidden text-right text-xs text-muted-foreground tabular sm:block"
        title={j.sched_cost ? `Counted at its learned cost; declared ${formatCpus(t.cpus)} CPU · ${formatGiB(t.memory)} GiB` : "Its declared cost"}
      >
        {formatCpus(j.sched_cost?.cpus ?? t.cpus)} CPU · {formatGiB(j.sched_cost?.memory ?? t.memory)} GiB
      </span>
      <span className="text-right text-xs text-muted-foreground tabular">{formatDuration(now - Date.parse(j.started_at!))}</span>
    </Link>
  )
}

function MachineCard({ m, jobs, held, now }: { m: Machine; jobs: Job[]; held?: string; now: number }) {
  const mem = parseSize(m.budget.memory)
  const usedCpu = m.budget.cpus - m.free_cpus
  const usedMem = mem - m.free_memory
  const Icon = m.platform.startsWith("darwin") ? LaptopIcon : ServerIcon
  const segs = (pick: (t: { cpus: number; memory: number }) => number, unit: string) =>
    jobs.map((j) => {
      const t = jobTotal(j.spec)
      return { id: j.id, value: pick(t), title: `${j.project}/${j.scope} · ${unit === "GiB" ? formatBytes(t.memory) : `${formatCpus(t.cpus)} CPU`}` }
    })
  const outside = outsideWork(m)
  const busy = [outside.cpu != null && `${pct(outside.cpu)} CPU`, outside.mem != null && `${Math.round(gib(outside.mem))} GiB memory`].filter(Boolean).join(", ")
  return (
    <div data-machine={m.name} className={cn("rounded-lg border bg-card", !m.online && "bg-transparent")}>
      <div className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-x-3 gap-y-4 p-4 md:grid-cols-[auto_minmax(0,1fr)_minmax(0,220px)_minmax(0,220px)_auto] md:gap-x-6">
        <span className={cn("flex size-8 items-center justify-center rounded-md border bg-subtle text-muted-foreground", !m.online && "opacity-60")}>
          <Icon className="size-4" />
        </span>
        <div className="min-w-0 space-y-1">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span className={cn("text-sm font-medium", !m.online && "text-muted-foreground")}>{m.name}</span>
            <MachineState m={m} />
          </div>
          <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
            <span className="font-mono text-2xs">{m.platform}</span>
            <span className="text-faint">·</span>
            <span className="tabular">{/^\d/.test(m.version) ? `v${m.version}` : m.version}</span>
            <span className="text-faint">·</span>
            <span>{m.online ? `seen ${formatAgo(m.last_seen, now)}` : `last seen ${formatAgo(m.last_seen, now)}`}</span>
            {m.state_by && m.state_at && (
              <>
                <span className="text-faint">·</span>
                <span data-state-by title={formatDateTime(m.state_at)}>
                  {STATE_VERB[m.state] ?? "Set"} by {m.state_by} {formatAgo(m.state_at, now)}
                </span>
              </>
            )}
            <span className="hidden items-center gap-1 pl-1 sm:flex">
              {(m.labels ?? []).map((l) => (
                <LabelChip key={l} k="label" v={l} className="[&>span:first-child]:hidden" />
              ))}
            </span>
          </div>
          {m.upgrade && <UpgradeLine u={m.upgrade} jobs={m.jobs?.length ?? 0} />}
          {m.online && m.host?.availability && (
            <div className="flex items-center gap-1.5 pt-0.5 text-xs text-muted-foreground" data-owner={m.host.availability.state}>
              <span className="size-1.5 shrink-0 rounded-full bg-st-neutral" />
              <span>
                {m.host.availability.state === "paused" ? "Paused by its owner" : "Off its owner's schedule"}
                {m.host.availability.until && ` until ${formatDateTime(m.host.availability.until)}`}; takes no jobs
              </span>
            </div>
          )}
          <DiskLine m={m} />
          <HealthLine m={m} />
          <QuarantineLine m={m} now={now} />
          {busy && (
            <div className="flex items-center gap-1.5 pt-0.5 text-xs text-muted-foreground" data-busy-outside>
              <span className="size-1.5 shrink-0 rounded-full bg-st-lost" />
              <span>
                Busy outside Pitlane: <span className="text-foreground tabular">{busy}</span>
              </span>
            </div>
          )}
        </div>
        <div className="col-start-3 row-start-1 md:col-start-5">
          <MachineMenu m={m} />
        </div>
        <HostPanel m={m} now={now} className="col-span-3 md:col-span-1 md:col-start-3 md:row-start-1" />
        <Panel title="Pitlane budget" note="reserved by jobs" data-budget className="col-span-3 md:col-span-1 md:col-start-4 md:row-start-1">
          <Bar label="CPU" aria={`${m.name} CPU reserved`} value={usedCpu} total={m.budget.cpus} segments={segs((t) => t.cpus, "CPU")}>
            <span className="text-foreground">{formatCpus(usedCpu)}</span> of {formatCpus(m.budget.cpus)}
          </Bar>
          <Bar label="Memory" aria={`${m.name} memory reserved`} value={gib(usedMem)} total={gib(mem)} segments={segs((t) => gib(t.memory), "GiB")}>
            <span className="text-foreground">{formatGiB(usedMem)}</span> of {formatGiB(mem)} GiB
          </Bar>
          {m.budget.jobs != null && (
            <Bar label="Jobs" aria={`${m.name} job slots reserved`} value={Math.min(m.jobs?.length ?? 0, m.budget.jobs)} total={m.budget.jobs}>
              <span className="text-foreground">{m.jobs?.length ?? 0}</span> of {m.budget.jobs} · {m.free_jobs} free
            </Bar>
          )}
          {m.budget_override &&
            (budgetCapped(m) ? (
              <p className="text-2xs text-muted-foreground tabular" data-budget-set data-budget-capped title="This machine's agent does not apply a budget set on the server: it takes work up to its own budget until it is upgraded">
                Set here: {budgetText(m.budget_override)}, held to its own until its agent is upgraded
              </p>
            ) : (
              <p className="text-2xs text-muted-foreground tabular" data-budget-set title="Set on the server: it wins over the machine's own until reset">
                Set here{m.machine_budget ? `, its own: ${budgetText(m.machine_budget)}` : ""}
              </p>
            ))}
        </Panel>
      </div>
      {(jobs.length > 0 || held || m.online) && (
        <div className="border-t px-2 py-1.5">
          {jobs.map((j) => (
            <JobLine key={j.id} job={j} now={now} />
          ))}
          {held && (
            <div className="flex h-8 items-center gap-2.5 px-2 text-xs text-muted-foreground">
              <StatusIcon state="queued" />
              <span>
                Room kept for <span className="text-foreground">{held}</span>: takes only jobs that end before it can start
              </span>
            </div>
          )}
          {jobs.length === 0 && !held && (
            <div className="flex h-8 items-center px-2 text-xs text-muted-foreground">
              {m.state === "active" ? "No Pitlane jobs · waiting for one that fits" : "No Pitlane jobs"}
            </div>
          )}
        </div>
      )}
    </div>
  )
}

export function MachinesPage() {
  const search = useSearch({ from: "/app/machines" })
  const navigate = useNavigate({ from: "/machines" })
  const now = useNow()
  // Host stats arrive with no event: re-read them about as often as agents send them.
  const machines = useQuery({ ...q.machines(), refetchInterval: 15_000 })
  const jobs = useQuery(q.jobs({ states: ["running", "queued"], limit: 400 }))
  const [removedShown, setRemovedShown] = React.useState(REMOVED_PAGE)
  const cloud = useQuery({ ...q.cloud(removedShown), refetchInterval: 15_000 })
  const { can } = useSession()
  const [adding, setAdding] = React.useState(!!search.add)
  React.useEffect(() => {
    if (search.add) setAdding(true)
  }, [search.add])
  const setOpen = (o: boolean) => {
    setAdding(o)
    if (!o && search.add) navigate({ search: {}, replace: true })
  }

  const allMachines = machines.data ?? []
  // Cloud workers show in their own section; the summary counts only the org's own machines.
  const ms = allMachines.filter((m) => !m.cloud_worker)
  const all = jobs.data ?? []
  const cst = cloud.data
  const workers = cst?.workers ?? []
  const liveWorkers = workers.filter((w) => w.state !== "gone")
  const goneWorkers = workers.filter((w) => w.state === "gone")
  const byWorker = new Map(allMachines.filter((m) => m.cloud_worker).map((m) => [m.cloud_worker!, m]))
  const jobById = new Map(all.map((j) => [j.id, j]))
  // Admins see it to set it up; others once a provider is configured.
  const showCloud = !!cst && (can("admin") || (cst.providers ?? []).length > 0 || workers.length > 0)
  const running = all.filter((j) => j.state === "running")
  const queued = all.filter((j) => j.state === "queued")
  // Machines whose room the scheduler keeps for a waiting job (others are "held for #N").
  const held = new Map([...heldMachines(queued)].map(([m, j]) => [m, jobLabel(j)]))
  const online = ms.filter((m) => m.online)
  const limited = online.filter((m) => m.budget.jobs != null)
  const totalSlots = limited.reduce((a, m) => a + (m.budget.jobs ?? 0), 0)
  const freeSlots = limited.reduce((a, m) => a + (m.free_jobs ?? 0), 0)
  const totalCpu = online.reduce((a, m) => a + m.budget.cpus, 0)
  const usedCpu = online.reduce((a, m) => a + m.budget.cpus - m.free_cpus, 0)
  const totalMem = online.reduce((a, m) => a + parseSize(m.budget.memory), 0)
  const usedMem = online.reduce((a, m) => a + parseSize(m.budget.memory) - m.free_memory, 0)
  // The hosts as a whole: CPU weighted by cores, memory summed, over machines with fresh stats.
  const hosts = online.map(freshHost).filter((h): h is HostStats => !!h)
  const cpuHosts = hosts.filter((h) => h.cpu_percent != null && h.cpus)
  const hostCores = cpuHosts.reduce((a, h) => a + h.cpus!, 0)
  const hostCpu = hostCores ? cpuHosts.reduce((a, h) => a + h.cpu_percent! * h.cpus!, 0) / hostCores : undefined
  const memHosts = hosts.filter((h) => h.mem_used != null && h.mem_total)
  const hostMemTotal = memHosts.reduce((a, h) => a + h.mem_total!, 0)
  const hostMemUsed = memHosts.reduce((a, h) => a + h.mem_used!, 0)
  const hostParts = [
    hostCpu != null && (
      <>
        <span className="text-foreground">{pct(hostCpu)}</span> CPU
      </>
    ),
    hostMemTotal > 0 && (
      <>
        <span className="text-foreground">{Math.round(gib(hostMemUsed))}</span> of {Math.round(gib(hostMemTotal))} GiB used
      </>
    ),
  ].filter(Boolean)

  return (
    <Page crumbs={[{ label: "Machines" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
          <div>
            <h1 className="text-base font-semibold">Machines</h1>
            <p className="mt-0.5 flex flex-wrap gap-x-3 gap-y-0.5 text-sm text-muted-foreground tabular" data-summary>
              <span>
                {online.length} of {ms.length} online
                {liveWorkers.length > 0 && ` · ${plural(liveWorkers.length, "cloud worker")}`}
              </span>
              {hostParts.length > 0 && (
                <span data-summary-host>
                  Hosts{" "}
                  {hostParts.map((p, i) => (
                    <React.Fragment key={i}>
                      {i > 0 && ", "}
                      {p}
                    </React.Fragment>
                  ))}
                </span>
              )}
              <span data-summary-budget>
                Pitlane reserved <span className="text-foreground">{formatCpus(usedCpu)}</span> of {totalCpu} CPU, <span className="text-foreground">{formatGiB(usedMem)}</span> of {formatGiB(totalMem)} GiB
                {totalSlots > 0 && ` · ${freeSlots} of ${totalSlots} job slots free${limited.length < online.length ? " on capped machines" : ""}`}
              </span>
            </p>
          </div>
          {can("admin") && <Button size="sm" onClick={() => setOpen(true)}>
            <PlusIcon /> Add machine
          </Button>}
        </div>
        {can("admin") && <PendingRequests now={now} machines={ms.map((m) => m.name)} />}
        {showCloud && <CloudPanel st={cst} />}
        {showCloud && <h2 className="mb-2 text-xs font-medium text-muted-foreground">Your machines</h2>}
        <div className="grid grid-cols-1 gap-3">
          {machines.isError ? (
            <LoadError error={machines.error} what="machines" />
          ) : machines.isPending ? (
            Array.from({ length: 3 }, (_, i) => <Skeleton key={i} className="h-28 w-full rounded-lg" />)
          ) : ms.length === 0 ? (
            <EmptyState icon={ServerIcon} title="No machines yet">
              <p className="max-w-sm text-sm text-muted-foreground">
                Jobs run on machines that join this server: a laptop, a workstation or a Linux box with OrbStack, Docker Desktop or Docker Engine.
              </p>
              {can("admin") ? (
                <Button size="sm" className="mt-2" onClick={() => setOpen(true)}>
                  <PlusIcon /> Add a machine
                </Button>
              ) : (
                <p className="text-xs text-muted-foreground">Ask an admin for a join code, or to approve your machine's join request.</p>
              )}
            </EmptyState>
          ) : (
            ms.map((m) => <MachineCard key={m.name} m={m} jobs={running.filter((j) => j.machine === m.name)} held={held.get(m.name)} now={now} />)
          )}
        </div>
        {showCloud && liveWorkers.length > 0 && (
          <section aria-label="Cloud workers" className="mt-5">
            <h2 className="mb-2 text-xs font-medium text-muted-foreground">Cloud workers</h2>
            <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,300px),1fr))] gap-3">
              {liveWorkers.map((w) => {
                const m = byWorker.get(w.name)
                return <CloudWorkerCard key={w.name} w={w} m={m} running={running.filter((j) => m && j.machine === m.name)} limit={cst.wait_exceeds} jobs={jobById} now={now} />
              })}
            </div>
          </section>
        )}
        {showCloud && (
          <RemovedWorkers
            ws={goneWorkers}
            total={cst.removed ?? 0}
            cost={cst.removed_cost ?? 0}
            now={now}
            loadMore={() => setRemovedShown((n) => n + REMOVED_PAGE)}
            loadingMore={cloud.isPlaceholderData}
          />
        )}
        <p className="mt-4 text-xs text-muted-foreground">
          Host is the whole machine, Pitlane's jobs and everything else on it. Machines pull work that fits their free Pitlane budget and, on Linux, the memory their host has free, choosing by priority, fair share and fit; jobs are counted at their learned cost once their scope has 3 runs. A draining machine finishes its jobs and takes no new ones.
        </p>
      </div>
      <AddMachineDialog open={adding} onOpenChange={setOpen} />
    </Page>
  )
}

/** An older agent takes work only up to its own budget, so a server budget above it shows as held. */
function budgetCapped(m: Machine): boolean {
  const o = m.budget_override
  return o?.cpus !== undefined && !m.server_budget && (m.budget.cpus < o.cpus || parseSize(m.budget.memory) < parseSize(o.memory))
}

const UPGRADE_TEXT: Record<string, string> = {
  waiting: "waits for another machine to finish upgrading",
  downloading: "downloading; still takes jobs",
  draining: "takes no new jobs; upgrades once its running jobs finish",
  installing: "installing; restarts in a moment",
}

/** An agent that swapped its binary but has not come back on the new version after this long. */
const STUCK_MS = 2 * 60 * 1000

/** The machine's place in the rollout of the server's release (Settings: agent_upgrades). */
function UpgradeLine({ u, jobs }: { u: MachineUpgrade; jobs: number }) {
  const failed = u.state === "failed"
  let text = failed ? `failed: ${u.error ?? "unknown error"}; tries again within the hour` : (UPGRADE_TEXT[u.state] ?? u.state)
  if (u.state === "draining" && jobs > 0) text = `takes no new jobs; upgrades once its ${jobs === 1 ? "running job finishes" : `${jobs} running jobs finish`}`
  const stuck = u.state === "installing" && Date.now() - Date.parse(u.since) > STUCK_MS
  if (stuck) text = "installed but has not come back on the new version; the rollout waits. Check the agent's log on the machine"
  return (
    <div className="flex items-center gap-1.5 pt-0.5 text-xs text-muted-foreground" data-upgrade={u.state}>
      <span className={cn("size-1.5 shrink-0 rounded-full", failed || stuck ? "bg-st-failed" : "bg-st-running")} />
      <span>
        Upgrade to <span className="tabular text-foreground">{u.version}</span>: {text}
      </span>
    </div>
  )
}
