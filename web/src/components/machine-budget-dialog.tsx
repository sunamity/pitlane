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
import { parseSize, type Budget, type BudgetOverride, type Machine } from "@/lib/api/types"
import { budgetText, formatGiB } from "@/lib/format"

/** The memory form the server takes for a budget (store.CheckBudget). */
const PLAIN_SIZE = /^[0-9]+(\.[0-9]+)?(KiB|MiB|GiB|TiB|K|M|G)$/

/** A size exactly, in the form the server takes: as stored when it is in that form already, else in the largest unit that divides it (a decimal of GiB if none does). */
function exactSize(s: string): string {
  if (PLAIN_SIZE.test(s)) return s
  const bytes = parseSize(s)
  for (const [unit, n] of [["GiB", 1024 ** 3], ["MiB", 1024 ** 2], ["KiB", 1024]] as const) {
    if (bytes > 0 && bytes % n === 0) return `${bytes / n}${unit}`
  }
  return `${bytes / 1024 ** 3}GiB`
}

/** The budget the dialog starts from and Save must differ from: the one set here, else the machine's own. */
const startBudget = (m: Machine): Budget => ({ ...(m.machine_budget ?? m.budget), ...m.budget_override })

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
  const [jobs, setJobs] = React.useState("")
  const save = useMutation({
    mutationFn: (r: BudgetOverride | { reset: true }) => api.machinesSetBudget(m!.name, r),
    onSuccess: (res) => {
      void qc.invalidateQueries({ queryKey: ["machines"] })
      toast(res.budget_override ? `${res.name}: ${budgetText(res.budget_override)}` : `${res.name} uses its own budget`, {
        description: res.budget_override ? "Set here, until you reset it." : budgetText(res.budget),
      })
      onOpenChange(false)
    },
  })
  React.useEffect(() => {
    if (m) {
      // Exact values, never rounded: a field left alone must save as it was.
      const b = startBudget(m)
      setCpus(String(b.cpus))
      setMemory(exactSize(b.memory))
      setJobs(String(m.budget_override?.jobs ?? ""))
      save.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [m?.name])

  const own = m?.machine_budget
  const host = m ? hostTotals(m) : undefined
  const nCpus = Number(cpus)
  const mem = memory.trim()
  const nJobs = Number(jobs)
  const start = m ? startBudget(m) : undefined
  const validJobs = jobs === "" || (/^\d+$/.test(jobs) && Number.isSafeInteger(nJobs) && nJobs > 0)
  const valid = cpus.trim() !== "" && nCpus > 0 && PLAIN_SIZE.test(mem) && validJobs
  const memBytes = valid ? parseSize(mem) : 0
  const over = valid && !!host && ((!!host.cpus && nCpus > host.cpus) || (!!host.mem && memBytes > host.mem))
  // Saving the budget it starts from would change nothing, or freeze the machine's own as one set here.
  const pairChanged = !!start && (nCpus !== start.cpus || memBytes !== parseSize(start.memory))
  const jobsChanged = nJobs !== (m?.budget_override?.jobs ?? 0)
  const unchanged = !pairChanged && !jobsChanged
  // Its agent asks for work up to its own budget: older than this feature, or not polled since its upgrade.
  const old = m && !m.server_budget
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
              if (!valid || unchanged || save.isPending) return
              save.mutate(pairChanged ? { cpus: nCpus, memory: mem, jobs: jobsChanged ? nJobs : undefined } : { jobs: nJobs })
            }}
          >
            <div className="grid grid-cols-2 gap-3 px-5 py-4">
              <Field label="CPUs">
                <Input value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" autoFocus className="h-8 text-sm tabular" aria-invalid={cpus !== "" && !(nCpus > 0)} />
              </Field>
              <Field label="Memory">
                <Input value={memory} onChange={(e) => setMemory(e.target.value)} placeholder="8GiB" className="h-8 text-sm" aria-invalid={mem !== "" && !PLAIN_SIZE.test(mem)} />
              </Field>
              <Field label="Maximum concurrent jobs" className="col-span-2" hint={!validJobs ? "Enter a positive whole number or leave blank." : m.budget_override?.jobs ? "Clear to use the machine’s own limit." : undefined}>
                <Input value={jobs} onChange={(e) => setJobs(e.target.value)} inputMode="numeric" placeholder={own?.jobs ? String(own.jobs) : "Unlimited"} className="h-8 text-sm tabular" aria-invalid={!validJobs} />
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
                  {m.name}'s agent asks for work only up to its own CPU and memory budget: until it is upgraded, a budget set here can only lower it. The job limit always applies.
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
              <Button type="submit" size="sm" disabled={!valid || unchanged || save.isPending}>
                Save
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}
