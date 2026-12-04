import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { PencilIcon, PlusIcon, XIcon } from "lucide-react"
import { toast } from "sonner"
import { LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Skeleton } from "@/components/ui/skeleton"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { Settings } from "@/lib/api/types"
import { useSession } from "@/lib/session"

const FIELDS: { key: Exclude<keyof Settings, "limits">; help: string; placeholder: string }[] = [
  { key: "lease_ttl", help: "A machine that misses heartbeats this long loses the job; it is requeued.", placeholder: "30s" },
  { key: "max_attempts", help: "Lease expiries after which a job ends as lost.", placeholder: "2" },
  { key: "log_max", help: "Largest stored log per job, all attempts.", placeholder: "32MiB" },
  { key: "retention", help: "Finished jobs, logs and outputs are deleted after this (0 keeps them).", placeholder: "30d" },
  { key: "reserve_after", help: "After this wait, one machine is held for the first queued job (0 disables).", placeholder: "10m" },
]

function Row({ k, v, help }: { k: string; v: React.ReactNode; help: string }) {
  return (
    <div className="grid gap-1 border-b border-border/60 px-4 py-3 last:border-0 sm:grid-cols-[180px_minmax(0,1fr)_160px] sm:items-center sm:gap-4">
      <span className="font-mono text-xs">{k}</span>
      <span className="text-xs text-muted-foreground">{help}</span>
      <span className="text-sm font-medium tabular sm:text-right">{v}</span>
    </div>
  )
}

function EditDialog({ settings, open, onOpenChange }: { settings: Settings; open: boolean; onOpenChange: (o: boolean) => void }) {
  const qc = useQueryClient()
  const [draft, setDraft] = React.useState(settings)
  const [limits, setLimits] = React.useState<[string, string][]>([])
  const [error, setError] = React.useState<ApiError | null>(null)
  React.useEffect(() => {
    if (open) {
      setDraft(settings)
      setLimits(Object.entries(settings.limits ?? {}).map(([k, v]) => [k, String(v)]))
      setError(null)
    }
  }, [open, settings])
  const save = useMutation({
    mutationFn: () => {
      const l: Record<string, number> = {}
      for (const [k, v] of limits) if (k.trim()) l[k.trim()] = Number(v)
      return api.settingsPut({ ...draft, max_attempts: Number(draft.max_attempts), limits: l })
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["settings"] })
      toast("Settings saved")
      onOpenChange(false)
    },
    onError: (e) => setError(e instanceof ApiError ? e : new ApiError(0, { code: "error", message: String(e) })),
  })
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100svh-2rem)] grid-cols-[minmax(0,1fr)] overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle className="text-base">Edit settings</DialogTitle>
          <DialogDescription>Durations like 30s, 10m, 30d; sizes like 32MiB.</DialogDescription>
        </DialogHeader>
        <div className="grid gap-3">
          {FIELDS.map((f) => (
            <label key={f.key} className="grid gap-1">
              <span className="font-mono text-xs">{f.key}</span>
              <Input value={String(draft[f.key] ?? "")} placeholder={f.placeholder} onChange={(e) => setDraft({ ...draft, [f.key]: e.target.value })} className="h-8 text-sm" />
              <span className="text-2xs text-muted-foreground">{f.help}</span>
            </label>
          ))}
          <div className="grid gap-1.5">
            <span className="font-mono text-xs">limits</span>
            <span className="text-2xs text-muted-foreground">At most this many jobs of a class run at once, across all machines.</span>
            {limits.map(([k, v], i) => (
              <div key={i} className="flex items-center gap-2">
                <Input value={k} placeholder="class" onChange={(e) => setLimits(limits.map((x, j) => (j === i ? [e.target.value, x[1]] : x)))} className="h-8 flex-1 text-sm" aria-label="Class" />
                <Input value={v} inputMode="numeric" onChange={(e) => setLimits(limits.map((x, j) => (j === i ? [x[0], e.target.value] : x)))} className="h-8 w-20 text-sm tabular" aria-label="Limit" />
                <Button variant="ghost" size="icon-sm" aria-label="Remove limit" onClick={() => setLimits(limits.filter((_, j) => j !== i))}>
                  <XIcon />
                </Button>
              </div>
            ))}
            <Button variant="ghost" size="xs" className="w-fit text-muted-foreground" onClick={() => setLimits([...limits, ["", "1"]])}>
              <PlusIcon /> Add a class limit
            </Button>
          </div>
          {error && (
            <p role="alert" className="text-xs text-destructive">
              {error.message}
              {error.next && <span className="text-muted-foreground"> · Next: {error.next}</span>}
            </p>
          )}
        </div>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" disabled={save.isPending} onClick={() => save.mutate()}>
            Save settings
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function SettingsPage() {
  const settings = useQuery(q.settings())
  const s = settings.data
  const { can } = useSession()
  const [editing, setEditing] = React.useState(false)
  return (
    <Page crumbs={[{ label: "Admin" }, { label: "Settings" }]}>
      <div className="mx-auto max-w-[920px] px-4 py-5 md:px-6">
        <PageTitle title="Settings" sub="Server-wide knobs. Changes apply to new leases; queued jobs keep their frozen spec.">
          {can("admin") && s && (
            <Button size="sm" variant="outline" className="shadow-none" onClick={() => setEditing(true)}>
              <PencilIcon /> Edit
            </Button>
          )}
        </PageTitle>
        {settings.isError ? (
          <LoadError error={settings.error} what="settings" />
        ) : !s ? (
          <Skeleton className="h-72 rounded-lg" />
        ) : (
          <div className="rounded-lg border bg-card">
            <Row k="limits" v={Object.entries(s.limits ?? {}).map(([c, n]) => `${c}: ${n}`).join(", ") || "none"} help="At most this many jobs of a class run at once, across all machines." />
            {FIELDS.map((f) => (
              <Row key={f.key} k={f.key} v={String(s[f.key])} help={f.help} />
            ))}
          </div>
        )}
        {!can("admin") && <p className="mt-3 text-xs text-muted-foreground">Read only: changing settings needs an admin token.</p>}
      </div>
      {s && <EditDialog settings={s} open={editing} onOpenChange={setEditing} />}
    </Page>
  )
}
