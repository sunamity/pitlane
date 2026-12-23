// Cloud overflow settings (admin only): on or off, when a worker starts, how many, when an idle
// one goes, and the Ubicloud account. The token is write-only: left empty, the stored one stays.
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Field } from "@/components/add-machine-dialog"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import type { CloudConfig, CloudProviderConfig, CloudSize } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { cn } from "@/lib/utils"

const DURATION = /^\d+(\.\d+)?(s|m|h|d)(\d+(s|m|h))*$/
const okDur = (s: string) => s.trim() === "" || DURATION.test(s.trim())
const okCount = (s: string) => s.trim() === "" || (/^\d+$/.test(s.trim()) && Number(s) > 0)

/** The provider the dialog edits: the first one, else a new Ubicloud one. */
const firstProvider = (c?: CloudConfig): CloudProviderConfig =>
  c?.providers?.[0] ?? { name: "ubicloud", kind: "ubicloud", ubicloud: { project_id: "", location: "eu-central-h1" } }

/** Turn cloud overflow on or off, keeping the rest of the config as stored. */
export function useCloudEnable() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: async (on: boolean) => api.cloudConfigPut({ ...(await api.cloudConfigGet()), enabled: on }),
    onSuccess: (c) => {
      void qc.invalidateQueries({ queryKey: ["machines", "cloud"] })
      toast(c.enabled ? "Cloud overflow is on" : "Cloud overflow is off", {
        description: c.enabled ? "Workers start only for jobs your machines would leave waiting too long." : "No new workers; idle ones are deleted, busy ones after their jobs.",
      })
    },
    onError: (e) => toastError(e, "Saving failed"),
  })
}

/**
 * The sizes setting after choosing a new largest size. A list of its own keeps its names up to
 * that size, with their costs, and gains it; without one, every size up to it (none: all).
 */
export function sizesUpTo(offered: CloudSize[], largest: string, had?: CloudProviderConfig["sizes"]): CloudProviderConfig["sizes"] {
  const i = offered.findIndex((s) => s.name === largest)
  if (i < 0) return had
  const upTo = offered.slice(0, i + 1).map((s) => s.name)
  if (had?.length) {
    const kept = had.filter((h) => upTo.includes(h.name))
    if (!kept.some((h) => h.name === largest)) kept.push({ name: largest })
    return kept.sort((a, b) => upTo.indexOf(a.name) - upTo.indexOf(b.name))
  }
  if (i === offered.length - 1) return undefined
  return upTo.map((name) => ({ name }))
}

/** The largest size a sizes setting allows: the largest offered one it names (any, without one). */
const largestOf = (offered: CloudSize[], sizes?: CloudProviderConfig["sizes"]) => {
  const allowed = new Set((sizes ?? []).map((s) => s.name))
  const ok = offered.filter((s) => allowed.size === 0 || allowed.has(s.name))
  return ok.length ? ok[ok.length - 1].name : ""
}

/** offered: all the sizes the provider offers, smallest first (cloud.status). */
export function CloudSettingsDialog({ open, onOpenChange, offered = [] }: { open: boolean; onOpenChange: (o: boolean) => void; offered?: CloudSize[] }) {
  const qc = useQueryClient()
  const cfg = useQuery({ ...q.cloudConfig(), enabled: open })
  const [enabled, setEnabled] = React.useState(false)
  const [wait, setWait] = React.useState("")
  const [max, setMax] = React.useState("")
  const [idle, setIdle] = React.useState("")
  const [project, setProject] = React.useState("")
  const [location, setLocation] = React.useState("")
  const [token, setToken] = React.useState("")
  const [largest, setLargest] = React.useState("")
  const [maxCpus, setMaxCpus] = React.useState("")
  React.useEffect(() => {
    if (!open || !cfg.data) return
    const c = cfg.data
    const p = firstProvider(c)
    setEnabled(c.enabled)
    setWait(c.scale_up_when_wait_exceeds ?? "")
    setMax(c.max_workers ? String(c.max_workers) : "")
    setIdle(p.idle_timeout ?? "")
    setMaxCpus(p.max_cpus ? String(p.max_cpus) : "")
    setProject(p.ubicloud?.project_id ?? "")
    setLocation(p.ubicloud?.location ?? "")
    setToken("")
    setLargest(largestOf(offered, p.sizes))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, cfg.data])

  const save = useMutation({
    mutationFn: () => {
      const c = cfg.data!
      const p = firstProvider(c)
      const n = max.trim() ? Number(max) : undefined
      // Only what was edited changes: a provider cap of its own stays unless it was the org's.
      const linked = p.max_workers === undefined || p.max_workers === c.max_workers
      const prov: CloudProviderConfig = {
        ...p,
        max_workers: linked ? n : p.max_workers,
        max_cpus: maxCpus.trim() ? Number(maxCpus) : undefined,
        idle_timeout: idle.trim() || undefined,
        sizes: largest === largestOf(offered, p.sizes) ? p.sizes : sizesUpTo(offered, largest, p.sizes),
        credential: token.trim() || undefined,
        ubicloud: { ...p.ubicloud, project_id: project.trim(), location: location.trim() || undefined },
      }
      return api.cloudConfigPut({
        ...c,
        enabled,
        scale_up_when_wait_exceeds: wait.trim() || undefined,
        max_workers: n,
        providers: [prov, ...(c.providers ?? []).slice(1)],
      })
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["machines", "cloud"] })
      toast("Cloud overflow saved")
      onOpenChange(false)
    },
  })
  React.useEffect(() => {
    if (open) save.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const hasToken = !!cfg.data && firstProvider(cfg.data).credential_set
  const valid = okDur(wait) && okDur(idle) && okCount(max) && okCount(maxCpus) && project.trim() !== "" && (hasToken || token.trim() !== "")
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] gap-0 p-0 sm:max-w-[460px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Cloud overflow</DialogTitle>
          <DialogDescription className="text-sm">Workers at Ubicloud for jobs your own machines would leave waiting too long. They bill by the minute while they exist.</DialogDescription>
        </DialogHeader>
        {cfg.isError ? (
          <p className="px-5 py-4 text-sm text-st-failed">Could not read the config: {String(cfg.error)}</p>
        ) : !cfg.data ? (
          <p className="px-5 py-4 text-sm text-muted-foreground">Loading…</p>
        ) : (
          <form
            className="contents"
            onSubmit={(e) => {
              e.preventDefault()
              if (valid && !save.isPending) save.mutate()
            }}
          >
            <div className="grid grid-cols-2 gap-3 px-5 py-4">
              <div className="col-span-2 flex items-center justify-between gap-3 rounded-md border bg-subtle px-3 py-2">
                <span className="grid">
                  <span className="text-sm font-medium">{enabled ? "On" : "Off"}</span>
                  <span className="text-2xs text-muted-foreground">{enabled ? "Starts workers when the queue needs them." : "Starts nothing; deletes the workers there are."}</span>
                </span>
                <button
                  type="button"
                  role="switch"
                  aria-checked={enabled}
                  aria-label="Cloud overflow on"
                  onClick={() => setEnabled(!enabled)}
                  className={cn("relative h-5 w-9 shrink-0 rounded-full transition-colors", enabled ? "bg-brand" : "bg-meter-track")}
                >
                  <span className={cn("absolute top-0.5 size-4 rounded-full bg-background shadow-sm transition-[left]", enabled ? "left-[18px]" : "left-0.5")} />
                </button>
              </div>
              <Field label="Start a worker when a job would wait over" hint={!okDur(wait) ? "A duration like 30m or 1h." : undefined}>
                <Input value={wait} onChange={(e) => setWait(e.target.value)} placeholder="1h" className="h-8 text-sm tabular" aria-invalid={!okDur(wait)} />
              </Field>
              <Field label="Workers at once, at most" hint={!okCount(max) ? "A whole number above 0." : undefined}>
                <Input value={max} onChange={(e) => setMax(e.target.value)} inputMode="numeric" placeholder="2" className="h-8 text-sm tabular" aria-invalid={!okCount(max)} />
              </Field>
              <Field label="vCPUs at once, at most" className="col-span-2" hint={!okCount(maxCpus) ? "A whole number above 0, or empty for no limit." : "Your Ubicloud quota: VmVCpu under Project Settings → Quotas. Workers never pass it."}>
                <Input value={maxCpus} onChange={(e) => setMaxCpus(e.target.value)} inputMode="numeric" placeholder="No limit" className="h-8 text-sm tabular" aria-invalid={!okCount(maxCpus)} />
              </Field>
              <Field label="Delete a worker idle for" className="col-span-2" hint={!okDur(idle) ? "A duration like 30s or 2m." : "Its VM is deleted; a new one boots in under a minute."}>
                <Input value={idle} onChange={(e) => setIdle(e.target.value)} placeholder="1m" className="h-8 text-sm tabular" aria-invalid={!okDur(idle)} />
              </Field>
              {offered.length > 0 && (
                <Field label="Largest worker size" className="col-span-2" hint="Jobs are packed onto the smallest size that holds them, never above this.">
                  <Select value={largest} onValueChange={setLargest}>
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {offered.map((s) => (
                        <SelectItem key={s.name} value={s.name}>
                          <span className="font-mono text-xs">{s.name}</span>
                          <span className="text-muted-foreground tabular">
                            {s.cpus} CPU · {s.memory}
                            {s.cost_per_hour ? ` · $${s.cost_per_hour.toFixed(2)}/h` : ""}
                          </span>
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </Field>
              )}
              <Field label="Ubicloud project ID">
                <Input value={project} onChange={(e) => setProject(e.target.value)} placeholder="pj…" className="h-8 font-mono text-xs" aria-invalid={project.trim() === ""} />
              </Field>
              <Field label="Location">
                <Input value={location} onChange={(e) => setLocation(e.target.value)} placeholder="eu-central-h1" className="h-8 font-mono text-xs" />
              </Field>
              <Field label="API token" className="col-span-2" hint={hasToken ? "Set. Leave empty to keep it." : "A Ubicloud personal access token. It is stored sealed and never shown again."}>
                <Input value={token} onChange={(e) => setToken(e.target.value)} type="password" autoComplete="off" placeholder={hasToken ? "••••••••" : "pat-…"} className="h-8 font-mono text-xs" />
              </Field>
              {save.isError && <p className="col-span-2 text-xs text-st-failed">{String((save.error as Error)?.message ?? save.error)}</p>}
            </div>
            <DialogFooter className="mx-0 mb-0 rounded-b-xl border-t bg-subtle px-5 py-3">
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
