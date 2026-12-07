// Edit a machine's budget on the server (admin only). A budget set here wins over the machine's
// own (its agent config, --cpus/--memory at join) until it is reset; the machine keeps reporting
// its own, which comes back on reset.
import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { TriangleAlertIcon } from "lucide-react"
import { toast } from "sonner"
import { Field } from "@/components/add-machine-dialog"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import * as api from "@/lib/api/client"
import { parseSize, type Budget, type Machine } from "@/lib/api/types"
import { formatCpus, formatGiB } from "@/lib/format"

/** The memory form the server takes for a budget (store.CheckBudget). */
const PLAIN_SIZE = /^[0-9]+(\.[0-9]+)?(KiB|MiB|GiB|TiB|K|M|G)$/

export const budgetText = (b: Budget) => `${formatCpus(b.cpus)} CPU · ${b.memory}`

/** Whether the machine's agent polls by a budget set on the server: releases after v0.4.0. Older ones, and builds that are not a release, keep to their own. */
export function learnsServerBudget(version: string): boolean {
  const v = /^v?(\d+)\.(\d+)\.(\d+)$/.exec(version)
  if (!v) return false
  const [major, minor, patch] = v.slice(1).map(Number)
  return major > 0 || minor > 4 || (minor === 4 && patch > 0)
}

/** What caps the machine's jobs: the container runtime's VM on macOS, else the host. Unknown before its first host sample. */
function hostTotals(m: Machine): { what: string; cpus?: number; mem?: number } | undefined {
  const h = m.host
  if (!h) return undefined
  if (h.runtime_mem_total) return { what: "VM", cpus: h.runtime_cpus, mem: h.runtime_mem_total }
  if (!h.cpus && !h.mem_total) return undefined
  return { what: "host", cpus: h.cpus, mem: h.mem_total }
}

export function MachineBudgetDialog({ m, onOpenChange }: { m: Machine | null; onOpenChange: (o: boolean) => void }) {
  const qc = useQueryClient()
  const [cpus, setCpus] = React.useState("")
  const [memory, setMemory] = React.useState("")
  const save = useMutation({
    mutationFn: (r: { cpus: number; memory: string } | { reset: true }) => api.machinesSetBudget(m!.name, r),
    onSuccess: (res) => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(res.budget_override ? `${res.name}: ${budgetText(res.budget)}` : `${res.name} uses its own budget`, {
        description: res.budget_override ? "Set here, until you reset it." : budgetText(res.budget),
      })
      onOpenChange(false)
    },
  })
  React.useEffect(() => {
    if (m) {
      setCpus(formatCpus(m.budget.cpus))
      // Prefill in the form the server takes back (a machine may report e.g. "8 GiB").
      setMemory(PLAIN_SIZE.test(m.budget.memory) ? m.budget.memory : `${formatGiB(parseSize(m.budget.memory))}GiB`)
      save.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [m?.name])

  const own = m?.machine_budget
  const host = m ? hostTotals(m) : undefined
  const nCpus = Number(cpus)
  const mem = memory.trim()
  const valid = cpus.trim() !== "" && nCpus > 0 && PLAIN_SIZE.test(mem)
  const memBytes = valid ? parseSize(mem) : 0
  const over = valid && !!host && ((!!host.cpus && nCpus > host.cpus) || (!!host.mem && memBytes > host.mem))
  const old = m && !learnsServerBudget(m.version)
  const hostLine = host && [host.cpus && `${host.cpus} CPU`, host.mem && `${formatGiB(host.mem)} GiB`].filter(Boolean).join(" · ")
  return (
    <Dialog open={!!m} onOpenChange={onOpenChange}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] gap-0 p-0 sm:max-w-[420px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Budget of {m?.name}</DialogTitle>
          <DialogDescription className="text-sm">What Pitlane's jobs may use there at once. Set here, it wins over the machine's own until you reset it.</DialogDescription>
        </DialogHeader>
        {m && (
          <form
            className="contents"
            onSubmit={(e) => {
              e.preventDefault()
              if (valid) save.mutate({ cpus: nCpus, memory: mem })
            }}
          >
            <div className="grid grid-cols-2 gap-3 px-5 py-4">
              <Field label="CPUs">
                <Input value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" autoFocus className="h-8 text-sm tabular" aria-invalid={cpus !== "" && !(nCpus > 0)} />
              </Field>
              <Field label="Memory">
                <Input value={memory} onChange={(e) => setMemory(e.target.value)} placeholder="8GiB" className="h-8 text-sm" aria-invalid={mem !== "" && !PLAIN_SIZE.test(mem)} />
              </Field>
              <p className="col-span-2 flex flex-wrap gap-x-3 gap-y-0.5 text-2xs text-muted-foreground tabular" data-budget-hint>
                {hostLine && (
                  <span>
                    {host!.what === "VM" ? "Its VM" : "Its host"}: {hostLine}
                  </span>
                )}
                {own && <span>Machine's own: {budgetText(own)}</span>}
              </p>
              {over && (
                <p data-budget-over className="col-span-2 flex items-start gap-1.5 rounded-md border border-st-lost/40 bg-st-lost/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90">
                  <TriangleAlertIcon className="mt-0.5 size-3 shrink-0 text-st-lost" />
                  More than the {host!.what} has: its jobs could be slowed down, or killed for memory.
                </p>
              )}
              {old && (
                <p data-budget-old className="col-span-2 text-2xs text-pretty text-muted-foreground">
                  {m.name} runs {/^\d/.test(m.version) ? `v${m.version}` : m.version || "an unknown version"}: until it is upgraded it asks for work only up to its own budget, so a budget set here can only lower it.
                </p>
              )}
              {save.error && (
                <p role="alert" className="col-span-2 rounded-md border border-st-failed/30 bg-st-failed/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90">
                  {save.error.message}
                </p>
              )}
            </div>
            <DialogFooter className="mx-0 mb-0 rounded-b-xl border-t bg-subtle px-5 py-3">
              {m.budget_override && (
                <Button type="button" variant="ghost" size="sm" className="text-muted-foreground sm:mr-auto" disabled={save.isPending} onClick={() => save.mutate({ reset: true })}>
                  Use the machine's own
                </Button>
              )}
              <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={!valid || save.isPending}>
                Save
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}
