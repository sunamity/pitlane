import * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { CopyIcon, LaptopIcon, MoreHorizontalIcon, PauseIcon, PlayIcon, PlusIcon, ServerIcon, Trash2Icon, LogOutIcon } from "lucide-react"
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
import { LoadError } from "@/components/load-error"
import { LabelChip, Labels, useCopy } from "@/components/bits"
import { Page } from "@/components/shell"
import { StatusIcon } from "@/components/status-icon"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import { jobTotal, parseSize, type Job, type Machine } from "@/lib/api/types"
import { formatAgo, formatBytes, formatCpus, formatDuration, formatGiB } from "@/lib/format"
import { waitReasons } from "@/lib/queue"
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

/** Capacity used out of the budget. One segment per running job, 2px apart; calm colour even when full. */
function Meter({ label, used, total, unit, segments, className }: { label: string; used: number; total: number; unit?: string; segments: { id: string; value: number; title: string }[]; className?: string }) {
  const fmt = (n: number) => (Number.isInteger(n) ? String(n) : n.toFixed(1))
  return (
    <div className={cn("grid gap-1.5", className)}>
      <div className="flex items-baseline justify-between text-xs">
        <span className="text-muted-foreground">{label}</span>
        <span className="tabular">
          <span className="font-medium text-foreground">{fmt(used)}</span>
          <span className="text-muted-foreground">
            {" "}
            / {fmt(total)}
            {unit && ` ${unit}`}
          </span>
        </span>
      </div>
      <div className="flex h-1.5 gap-[2px] overflow-hidden rounded-full bg-meter-track" role="meter" aria-label={label} aria-valuemin={0} aria-valuemax={total} aria-valuenow={used}>
        {segments.map((s) => (
          <Tooltip key={s.id}>
            <TooltipTrigger asChild>
              <span className="h-full bg-meter first:rounded-l-full last:rounded-r-full hover:opacity-80" style={{ width: `${(s.value / total) * 100}%` }} />
            </TooltipTrigger>
            <TooltipContent>{s.title}</TooltipContent>
          </Tooltip>
        ))}
      </div>
    </div>
  )
}

function MachineMenu({ m }: { m: Machine }) {
  const qc = useQueryClient()
  const { copy } = useCopy()
  const { can } = useSession()
  const [removing, setRemoving] = React.useState(false)
  const act = useMutation({
    mutationFn: (op: "drain" | "pause" | "resume") => ({ drain: api.machinesDrain, pause: api.machinesPause, resume: api.machinesResume })[op](m.name),
    onSuccess: (r) => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(`${m.name} is ${(STATE_TEXT[r.state] ?? r.state).toLowerCase()}`)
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
              <DropdownMenuItem variant="destructive" onSelect={() => setRemoving(true)}>
                <Trash2Icon /> Remove…
              </DropdownMenuItem>
            </>
          )}
        </DropdownMenuContent>
      </DropdownMenu>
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
      <span className="hidden text-right text-xs text-muted-foreground tabular sm:block">
        {formatCpus(t.cpus)} CPU · {formatGiB(t.memory)} GiB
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
  return (
    <div className={cn("rounded-lg border bg-card", !m.online && "bg-transparent")}>
      <div className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-x-3 gap-y-3 p-4 md:grid-cols-[auto_minmax(0,1fr)_minmax(0,180px)_minmax(0,180px)_auto] md:items-center md:gap-x-6">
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
            <span className="hidden items-center gap-1 pl-1 sm:flex">
              {(m.labels ?? []).map((l) => (
                <LabelChip key={l} k="label" v={l} className="[&>span:first-child]:hidden" />
              ))}
            </span>
          </div>
        </div>
        <div className="col-start-3 row-start-1 md:col-start-5">
          <MachineMenu m={m} />
        </div>
        <Meter label="CPU" used={usedCpu} total={m.budget.cpus} segments={segs((t) => t.cpus, "CPU")} className="col-span-3 md:col-span-1 md:col-start-3 md:row-start-1" />
        <Meter label="Memory" used={usedMem / 1024 ** 3} total={mem / 1024 ** 3} unit="GiB" segments={segs((t) => t.memory / 1024 ** 3, "GiB")} className="col-span-3 md:col-span-1 md:col-start-4 md:row-start-1" />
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
                Held for <span className="text-foreground">{held}</span>: takes no jobs queued behind it until it fits
              </span>
            </div>
          )}
          {jobs.length === 0 && !held && (
            <div className="flex h-8 items-center px-2 text-xs text-muted-foreground">
              {m.state === "active" ? "Idle · waiting for a job that fits" : "No running jobs"}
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
  const machines = useQuery(q.machines())
  const jobs = useQuery(q.jobs({ states: ["running", "queued"], limit: 400 }))
  const settings = useQuery(q.settings())
  const { can } = useSession()
  const [adding, setAdding] = React.useState(!!search.add)
  React.useEffect(() => {
    if (search.add) setAdding(true)
  }, [search.add])
  const setOpen = (o: boolean) => {
    setAdding(o)
    if (!o && search.add) navigate({ search: {}, replace: true })
  }

  const ms = machines.data ?? []
  const all = jobs.data ?? []
  const running = all.filter((j) => j.state === "running")
  const queued = all.filter((j) => j.state === "queued")
  // The machine holding the starvation reservation, from the waiting job's reason (the server's,
  // or the local rules for older servers).
  const local = queued.some((j) => !j.wait_reason) && machines.data && settings.data ? waitReasons(queued, running, ms, settings.data, now) : undefined
  const held = new Map<string, string>()
  for (const j of queued) {
    const name = j.wait_reason ? /; (\S+) is held for it/.exec(j.wait_reason)?.[1] : local?.get(j.id)?.kind === "reserving" ? /Holding (\S+)/.exec(local.get(j.id)!.short)?.[1] : undefined
    if (name) held.set(name, j.title ?? `${j.project}/${j.scope}`)
  }
  const online = ms.filter((m) => m.online)
  const totalCpu = online.reduce((a, m) => a + m.budget.cpus, 0)
  const usedCpu = online.reduce((a, m) => a + m.budget.cpus - m.free_cpus, 0)
  const totalMem = online.reduce((a, m) => a + parseSize(m.budget.memory), 0)
  const usedMem = online.reduce((a, m) => a + parseSize(m.budget.memory) - m.free_memory, 0)

  return (
    <Page crumbs={[{ label: "Machines" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
          <div>
            <h1 className="text-base font-semibold">Machines</h1>
            <p className="mt-0.5 text-sm text-muted-foreground tabular">
              {online.length} of {ms.length} online · {formatCpus(usedCpu)} of {totalCpu} CPU and {formatGiB(usedMem)} of {formatGiB(totalMem)} GiB in use
            </p>
          </div>
          {can("admin") && <Button size="sm" onClick={() => setOpen(true)}>
            <PlusIcon /> Add machine
          </Button>}
        </div>
        <div className="grid gap-3">
          {machines.isError ? (
            <LoadError error={machines.error} what="machines" />
          ) : machines.isPending ? (
            Array.from({ length: 3 }, (_, i) => <Skeleton key={i} className="h-28 w-full rounded-lg" />)
          ) : ms.length === 0 ? (
            <div className="flex flex-col items-center gap-2 rounded-lg border border-dashed px-6 py-16 text-center">
              <ServerIcon className="size-6 text-faint" />
              <p className="text-sm font-medium">No machines yet</p>
              <p className="max-w-sm text-sm text-muted-foreground">
                Jobs run on machines that join this server: a laptop, a workstation or a Linux box with OrbStack, Docker Desktop or Docker Engine.
              </p>
              {can("admin") ? (
                <Button size="sm" className="mt-2" onClick={() => setOpen(true)}>
                  <PlusIcon /> Add a machine
                </Button>
              ) : (
                <p className="text-xs text-muted-foreground">Ask an admin for a join code.</p>
              )}
            </div>
          ) : (
            ms.map((m) => <MachineCard key={m.name} m={m} jobs={running.filter((j) => j.machine === m.name)} held={held.get(m.name)} now={now} />)
          )}
        </div>
        <p className="mt-4 text-xs text-muted-foreground">
          Machines pull the oldest job that fits their free budget. A draining machine finishes its jobs and takes no new ones.
        </p>
      </div>
      <AddMachineDialog open={adding} onOpenChange={setOpen} />
    </Page>
  )
}
