// Join requests from machines without a join code (admin only): each shows the verification code
// the machine prints, to compare before approving. Live: every machine.* event refreshes the list.
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { LaptopIcon, ServerIcon } from "lucide-react"
import { toast } from "sonner"
import { Field, labelList } from "@/components/add-machine-dialog"
import { LabelChip } from "@/components/bits"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { MachineRequest } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatCpus } from "@/lib/format"

function ApproveDialog({ r, onOpenChange }: { r: MachineRequest | null; onOpenChange: (o: boolean) => void }) {
  const qc = useQueryClient()
  const [name, setName] = React.useState("")
  const [cpus, setCpus] = React.useState("")
  const [memory, setMemory] = React.useState("")
  const [labels, setLabels] = React.useState("")
  const approve = useMutation({
    mutationFn: (req: MachineRequest) =>
      api.machinesApprove(req.id, {
        name: name.trim() || undefined,
        budget: { cpus: Number(cpus) || undefined, memory: memory.trim() || undefined },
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
      setName("")
      setCpus("")
      setMemory("")
      setLabels("")
      approve.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [r?.id])
  return (
    <Dialog open={!!r} onOpenChange={onOpenChange}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] gap-0 p-0 sm:max-w-[460px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Approve {r?.verify}</DialogTitle>
          <DialogDescription className="text-sm">
            Check that the machine shows this code. Leave a field empty to keep what it asked for.
          </DialogDescription>
        </DialogHeader>
        {r && (
          <form
            className="contents"
            onSubmit={(e) => {
              e.preventDefault()
              approve.mutate(r)
            }}
          >
            <div className="grid grid-cols-2 gap-3 px-5 py-4 sm:grid-cols-[1fr_88px_104px]">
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
              {approve.error && (
                <p role="alert" className="col-span-2 rounded-md border border-st-failed/30 bg-st-failed/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90 sm:col-span-3">
                  {approve.error instanceof ApiError ? approve.error.message : String(approve.error)}
                </p>
              )}
            </div>
            <DialogFooter className="mx-0 mb-0 rounded-b-xl border-t bg-subtle px-5 py-3">
              <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={approve.isPending}>
                Approve
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

function RequestRow({ r, now, onApprove }: { r: MachineRequest; now: number; onApprove: () => void }) {
  const qc = useQueryClient()
  const reject = useMutation({
    mutationFn: () => api.machinesReject(r.id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(`Rejected ${r.verify}`, { description: `${r.name} is told and writes nothing.` })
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
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
          <Icon className="size-3.5 text-muted-foreground" />
          <span className="text-sm font-medium">{r.name}</span>
          <span className="text-xs text-muted-foreground tabular">
            {formatCpus(r.budget.cpus)} CPU · {r.budget.memory}
          </span>
        </div>
        <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
          <span className="font-mono text-2xs">{r.platform || "unknown platform"}</span>
          <span className="text-faint">·</span>
          <span>
            from <span className="font-mono text-2xs text-foreground/85">{r.source}</span>
          </span>
          <span className="text-faint">·</span>
          <span>asked {formatAgo(r.created_at, now)}</span>
          {(r.labels ?? []).length > 0 && (
            <span className="flex items-center gap-1 pl-1">
              {(r.labels ?? []).map((l) => (
                <LabelChip key={l} k="label" v={l} className="[&>span:first-child]:hidden" />
              ))}
            </span>
          )}
        </div>
      </div>
      <div className="flex items-center gap-2 md:justify-end">
        <Button variant="ghost" size="sm" className="text-muted-foreground" onClick={() => reject.mutate()} disabled={reject.isPending}>
          Reject
        </Button>
        <Button size="sm" onClick={onApprove}>
          Approve…
        </Button>
      </div>
    </div>
  )
}

/** The Pending section of the Machines page; renders nothing while no machine waits. */
export function PendingRequests({ now }: { now: number }) {
  const requests = useQuery(q.machineRequests())
  const [approving, setApproving] = React.useState<MachineRequest | null>(null)
  const rs = requests.data ?? []
  if (rs.length === 0) return null
  return (
    <section aria-labelledby="pending-title" className="mb-6">
      <div className="mb-2 flex flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5">
        <h2 id="pending-title" className="text-sm font-semibold whitespace-nowrap">
          Pending <span className="ml-1 font-normal text-muted-foreground tabular">{rs.length}</span>
        </h2>
        <p className="text-xs text-muted-foreground">Approve only a code you can match with the machine.</p>
      </div>
      <div className="divide-y rounded-lg border border-st-queued/40 bg-card">
        {rs.map((r) => (
          <RequestRow key={r.id} r={r} now={now} onApprove={() => setApproving(r)} />
        ))}
      </div>
      <ApproveDialog r={approving} onOpenChange={(o) => !o && setApproving(null)} />
    </section>
  )
}
