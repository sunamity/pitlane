// Join requests from machines without a join code (admin only). The server shows their
// verification codes without the digits (KITE-····); only the machine shows them, so approving
// needs a person to read them off it. Live: every machine.* event refreshes the list.
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { BanIcon, LaptopIcon, MoreHorizontalIcon, ServerIcon, TriangleAlertIcon } from "lucide-react"
import { toast } from "sonner"
import { Field, labelList } from "@/components/add-machine-dialog"
import { LabelChip } from "@/components/bits"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { MachineRequest } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { budgetText, formatAgo, formatCpus, plural } from "@/lib/format"

function ApproveDialog({ r, onOpenChange }: { r: MachineRequest | null; onOpenChange: (o: boolean) => void }) {
  const qc = useQueryClient()
  const [digits, setDigits] = React.useState("")
  const [name, setName] = React.useState("")
  const [cpus, setCpus] = React.useState("")
  const [memory, setMemory] = React.useState("")
  const [jobs, setJobs] = React.useState("")
  const [labels, setLabels] = React.useState("")
  const word = r?.verify.split("-")[0] ?? ""
  const validJobs = jobs === "" || (/^\d+$/.test(jobs) && Number.isSafeInteger(Number(jobs)))
  const ready = digits.length === 4 && validJobs
  const approve = useMutation({
    // The code as the admin typed it, not the one on screen: a wrong code is refused by the server.
    mutationFn: () =>
      api.machinesApprove(`${word}-${digits}`, {
        name: name.trim() || undefined,
        budget: { cpus: Number(cpus) || undefined, memory: memory.trim() || undefined, jobs: jobs === "" ? undefined : Number(jobs) },
        labels: labels.trim() ? labelList(labels) : undefined,
      }),
    onSuccess: (res) => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(`Approved ${res.verify}`, { description: `${res.name} joins at its next poll, within a minute.` })
      onOpenChange(false)
    },
  })
  React.useEffect(() => {
    if (r) {
      setDigits("")
      setName("")
      setCpus("")
      setMemory("")
      setJobs("")
      setLabels("")
      approve.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [r?.id])
  return (
    <Dialog open={!!r} onOpenChange={onOpenChange}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] gap-0 p-0 sm:max-w-[460px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Approve {r?.name}</DialogTitle>
          <DialogDescription className="text-sm">
            Type the digits of the code the machine shows on its screen. Leave the other fields empty to keep what it asked for.
          </DialogDescription>
        </DialogHeader>
        {r && (
          <form
            className="contents"
            onSubmit={(e) => {
              e.preventDefault()
              if (ready) approve.mutate()
            }}
          >
            <div className="grid grid-cols-2 gap-3 px-5 py-4 sm:grid-cols-[1fr_88px_104px]">
              <label className="col-span-2 grid gap-1.5 sm:col-span-3">
                <span className="text-xs font-medium text-foreground/90">Verification code on the machine</span>
                <span className="flex items-center gap-2 font-mono text-lg font-semibold tracking-wide">
                  <span aria-hidden>{word}-</span>
                  <Input
                    value={digits}
                    onChange={(e) => setDigits(e.target.value.replace(/\D/g, "").slice(0, 4))}
                    inputMode="numeric"
                    autoComplete="off"
                    autoFocus
                    placeholder="0000"
                    aria-label={`Digits after ${word}-`}
                    className="h-9 w-24 font-mono text-lg font-semibold tracking-widest tabular"
                  />
                </span>
                <span className="text-2xs text-muted-foreground">Only the machine shows them: ask whoever is at it, or read them off its screen.</span>
              </label>
              <Field label="Name" hint="Taken names get -2, -3…" className="col-span-2 sm:col-span-3">
                <Input value={name} onChange={(e) => setName(e.target.value)} placeholder={r.name} className="h-8 text-sm" />
              </Field>
              <Field label="Labels" hint="Replace the requested ones" className="col-span-2 sm:col-span-1">
                <Input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder={(r.labels ?? []).join(", ") || "none"} className="h-8 text-sm" />
              </Field>
              <Field label="CPUs">
                <Input value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" placeholder={formatCpus(r.budget.cpus)} className="h-8 text-sm tabular" />
              </Field>
              <Field label="Memory">
                <Input value={memory} onChange={(e) => setMemory(e.target.value)} placeholder={r.budget.memory} className="h-8 text-sm" />
              </Field>
              <Field label="Maximum concurrent jobs" className="col-span-2 sm:col-span-3" hint={validJobs ? "Enter 0 for unlimited." : "Enter a whole number of 0 or more."}>
                <Input value={jobs} onChange={(e) => setJobs(e.target.value)} inputMode="numeric" placeholder={r.budget.jobs ? String(r.budget.jobs) : "Unlimited"} className="h-8 text-sm tabular" aria-invalid={!validJobs} />
              </Field>
              {approve.error && (
                <p role="alert" className="col-span-2 rounded-md border border-st-failed/30 bg-st-failed/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90 sm:col-span-3">
                  {approve.error instanceof ApiError && approve.error.code === "not_found"
                    ? `No pending request has the code ${word}-${digits}. Check the code on the machine.`
                    : approve.error.message}
                </p>
              )}
            </div>
            <DialogFooter className="mx-0 mb-0 rounded-b-xl border-t bg-subtle px-5 py-3">
              <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={!ready || approve.isPending}>
                Approve
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

function RequestRow({ r, now, clash, fromSource, onApprove }: { r: MachineRequest; now: number; clash?: string; fromSource: number; onApprove: () => void }) {
  const qc = useQueryClient()
  const done = () => void qc.invalidateQueries({ queryKey: ["machines"] })
  const reject = useMutation({
    mutationFn: () => api.machinesReject(r.id),
    onSuccess: () => {
      done()
      toast(`Rejected ${r.verify}`, { description: `${r.name} is told and writes nothing.` })
    },
    onError: (e) => toastError(e, "Reject failed"),
  })
  const rejectSource = useMutation({
    mutationFn: () => api.machinesRejectSource(r.source),
    onSuccess: (rs) => {
      done()
      toast(`Rejected ${plural(rs.length, "request")} from ${r.source}`)
    },
    onError: (e) => toastError(e, "Reject failed"),
  })
  const Icon = r.platform.startsWith("darwin") ? LaptopIcon : ServerIcon
  return (
    <div
      data-join-request={r.verify}
      className="grid grid-cols-1 items-center gap-x-6 gap-y-3 p-4 md:grid-cols-[148px_minmax(0,1fr)_auto]"
    >
      <div>
        <div className="text-2xs text-muted-foreground">Verification code</div>
        <div className="font-mono text-xl font-semibold tracking-wide tabular" aria-label={`Verification code ${r.verify}`}>
          {r.verify}
        </div>
      </div>
      <div className="min-w-0 space-y-1.5">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <Icon className="size-3.5 text-muted-foreground" />
          <span className="text-sm font-medium">{r.name}</span>
          {clash && (
            <span data-name-clash className="inline-flex items-center gap-1 rounded-[5px] border border-st-lost/40 bg-st-lost/8 px-1.5 text-2xs leading-5 text-foreground/90">
              <TriangleAlertIcon className="size-3 text-st-lost" />
              {clash}
            </span>
          )}
          <span className="text-xs text-muted-foreground tabular">
            {budgetText(r.budget)}
          </span>
        </div>
        <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
          <span data-source className="inline-flex h-5 items-center gap-1 rounded-[5px] border border-border px-1.5 text-2xs">
            <span>from</span>
            <span className="font-mono font-medium text-foreground">{r.source}</span>
            {fromSource > 1 && <span>· {fromSource} pending</span>}
          </span>
          <span className="font-mono text-2xs">{r.platform}</span>
          <span className="text-faint">·</span>
          <span>asked {formatAgo(r.created_at, now)}</span>
          {(r.labels ?? []).map((l) => (
            <LabelChip key={l} k="label" v={l} className="[&>span:first-child]:hidden" />
          ))}
        </div>
      </div>
      <div className="flex items-center gap-1.5 md:justify-end">
        <Button variant="ghost" size="sm" className="text-muted-foreground" onClick={() => reject.mutate()} disabled={reject.isPending}>
          Reject
        </Button>
        <Button size="sm" onClick={onApprove}>
          Approve…
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label={`More for ${r.verify}`}>
              <MoreHorizontalIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-64">
            <DropdownMenuItem variant="destructive" onSelect={() => rejectSource.mutate()}>
              <BanIcon />
              <span className="grid">
                Reject all from {r.source}
                <span className="text-2xs text-muted-foreground">Every undecided request from this address</span>
              </span>
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>
  )
}

/** The Pending section of the Machines page; renders nothing while no machine waits. */
export function PendingRequests({ now, machines }: { now: number; machines: string[] }) {
  const requests = useQuery(q.machineRequests())
  const [approving, setApproving] = React.useState<MachineRequest | null>(null)
  const rs = requests.data ?? []
  if (rs.length === 0) return null
  const count = (pick: (r: MachineRequest) => string, v: string) => rs.filter((r) => pick(r) === v).length
  // A name a machine already has (it would join as name-2), or that another request asks for.
  const clash = (r: MachineRequest) =>
    machines.includes(r.name) ? "name already in use" : count((x) => x.name, r.name) > 1 ? "duplicate name" : undefined
  return (
    <section aria-labelledby="pending-title" className="mb-6">
      <div className="mb-2 flex flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5">
        <h2 id="pending-title" className="text-sm font-semibold whitespace-nowrap">
          Pending <span className="ml-1 font-normal text-muted-foreground tabular">{rs.length}</span>
        </h2>
        <p className="text-xs text-muted-foreground">Approve only a code you read off the machine itself.</p>
      </div>
      <div className="divide-y rounded-lg border border-st-queued/40 bg-card">
        {rs.map((r) => (
          <RequestRow key={r.id} r={r} now={now} clash={clash(r)} fromSource={count((x) => x.source, r.source)} onApprove={() => setApproving(r)} />
        ))}
      </div>
      <ApproveDialog r={approving} onOpenChange={(o) => !o && setApproving(null)} />
    </section>
  )
}
