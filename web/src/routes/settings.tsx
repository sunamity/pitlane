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

type Field = { key: Exclude<keyof Settings, "limits">; help: string; placeholder: string; number?: boolean; nullable?: boolean; off?: string }

/** Every setting but the class limits, in groups (docs/architecture.md §3 for scheduling). */
const GROUPS: { title: string; fields: Field[] }[] = [
  {
    title: "Jobs",
    fields: [
      { key: "lease_ttl", help: "A machine that misses heartbeats this long loses the job; it is requeued.", placeholder: "30s" },
      { key: "max_attempts", help: "Lease expiries after which a job ends as lost.", placeholder: "2", number: true },
      { key: "log_max", help: "Largest stored log per job, all attempts.", placeholder: "32MiB" },
      { key: "retention", help: "Finished jobs, logs and outputs are deleted after this.", placeholder: "30d", off: "0 keeps them" },
      { key: "outputs_retention", help: "Finished jobs' outputs are deleted after this, before the jobs themselves. Those of a passed job stay at least cache_ttl.", placeholder: "0", off: "0: as long as the job" },
      { key: "join_requests", help: "Machines without a join code may ask to join; an admin approves them on the Machines page.", placeholder: "on", off: "off: invites only" },
      { key: "agent_upgrades", help: "Machines upgrade to the server's release (pitlane upgrade) one by one: each downloads the new binary while it still takes jobs, then finishes its running ones and restarts on it.", placeholder: "on", off: "off: cancels upgrades not yet installing; starts none" },
      { key: "upgrade_parallel", help: "Machines that may upgrade at the same time.", placeholder: "1", number: true },
      {
        key: "infra_retries",
        help: "A job whose machine failed it before its command started (Docker down, an image or service that would not start) runs again on another machine this many times; that attempt does not count toward max_attempts. Empty: the default, 2.",
        placeholder: "2",
        number: true,
        nullable: true,
        off: "0: no retries",
      },
      { key: "min_free_disk", help: "Free disk a machine keeps for jobs (on macOS and Windows its container runtime's VM disk). Below it the machine takes no new jobs and prunes its unused volumes and images early; running jobs go on.", placeholder: "15GiB", off: "0: off" },
    ],
  },
  {
    title: "Scheduling",
    fields: [
      { key: "profile_window", help: "Recent measured runs a scope's learned cost is taken from: memory from passed and failed runs, CPU and duration from passed ones.", placeholder: "20", number: true, off: "-1: declared costs only" },
      { key: "memory_headroom", help: "Multiplies the p90 of measured peak memory.", placeholder: "1.2", number: true, off: "at least 1" },
      {
        key: "memory_limit_factor",
        help: "A job scheduled below its declared memory gets a hard limit of its scheduling memory times this (never above declared); killed there, it runs again at its declared memory, and that attempt does not count. Empty: the default, 1.5.",
        placeholder: "1.5",
        number: true,
        nullable: true,
        off: "0: the declared limit",
      },
      { key: "cpu_overcommit", help: "Scheduled CPU may add up to this multiple of a machine's budget; memory never is.", placeholder: "1.25", number: true, off: "1" },
      { key: "pack_window", help: "Fitting jobs, in serving order, a machine chooses among by fit.", placeholder: "8", number: true, off: "1: first fit" },
      { key: "hold_max", help: "Longest a job is left for a better-suited machine.", placeholder: "15s", off: "0" },
      { key: "fair_halflife", help: "Half-life of each requester's recorded CPU time; the least-charged goes first.", placeholder: "1h", off: "0: FIFO within a priority" },
      { key: "starve_after", help: "After this wait a job is served in order, ahead of fair share, packing and backfill.", placeholder: "10m", off: "0" },
      { key: "preempt_after", help: "A higher-priority job waiting this long may stop preemptible jobs.", placeholder: "2m", off: "0" },
      { key: "backfill", help: "Behind a waiting big job, its machine takes only jobs that end before it can start.", placeholder: "on", off: "off: reservation rule only" },
      { key: "respect_host_memory", help: "A job waits while a machine's host, its other work counted, has less memory free than the job needs (Linux machines with recent host stats).", placeholder: "on", off: "off: the budget alone" },
      { key: "reserve_after", help: "When nothing predicts an end, one machine is held for the first job after this wait.", placeholder: "10m", off: "0" },
    ],
  },
  {
    title: "Images",
    fields: [
      { key: "build_timeout", help: "Longest a machine may take to build a project's image; not part of the job's timeout.", placeholder: "30m" },
      { key: "image_max", help: "Largest image a machine may upload to the server.", placeholder: "8GiB" },
      { key: "image_retention", help: "Images not used for this long are deleted from the server.", placeholder: "14d", off: "0 keeps them" },
      { key: "image_keep", help: "Each project's newest image keys per platform are kept, however old.", placeholder: "3", number: true },
      { key: "images_total_max", help: "All stored images together; past it the least recently used go (never one a queued or running job needs).", placeholder: "50GiB", off: "0: no cap" },
    ],
  },
  {
    title: "Shared caches",
    fields: [
      { key: "cache_sync_max", help: "Synced cache entries of every project together; past it the least recently used go.", placeholder: "20GiB", off: "0: no cap" },
      { key: "cache_entry_max", help: "Largest synced cache entry a machine may upload.", placeholder: "1GiB" },
    ],
  },
  {
    title: "Test-result cache",
    fields: [
      { key: "cache_ttl", help: "A job that passed answers later jobs with the same inputs for this long; they finish at once as cache hits.", placeholder: "7d", off: "0: every job runs" },
    ],
  },
  {
    title: "Approvals",
    fields: [
      { key: "attachment_max", help: "Largest screenshot or video an agent may attach for approval.", placeholder: "25MiB" },
      { key: "attachments_project_max", help: "One project's attachments together; an upload past it is refused, nothing is evicted.", placeholder: "2GiB", off: "0: no cap" },
      { key: "attachments_total_max", help: "Every project's attachments together, refused the same way.", placeholder: "10GiB", off: "0: no cap" },
      { key: "approval_retention", help: "Approvals decided, or whose pull request closed, this long ago go with their attachments.", placeholder: "14d", off: "0 keeps them" },
    ],
  },
]
const FIELDS = GROUPS.flatMap((g) => g.fields)

function Row({ k, v, help, off }: { k: string; v: React.ReactNode; help: string; off?: string }) {
  return (
    <div data-setting={k} className="grid gap-1 border-b border-border/60 px-4 py-3 last:border-0 sm:grid-cols-[180px_minmax(0,1fr)_120px] sm:items-center sm:gap-4">
      <span className="font-mono text-xs">{k}</span>
      <span className="text-xs text-muted-foreground">
        {help}
        {off && <span className="text-faint"> Off: {off}.</span>}
      </span>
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
      const out: Settings = { ...draft, limits: l }
      // Inputs give strings: numbers go back as numbers, so settings.put sees the same types.
      for (const f of FIELDS) {
        const v = draft[f.key]
        if (f.number) (out as unknown as Record<string, unknown>)[f.key] = f.nullable && (v === null || String(v).trim() === "") ? null : Number(v)
      }
      return api.settingsPut(out)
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
        <div className="grid grid-cols-1 gap-3">
          {GROUPS.map((g) => (
            <React.Fragment key={g.title}>
              <h3 className="mt-1 text-xs font-medium text-muted-foreground">{g.title}</h3>
              {g.fields.map((f) => (
                <label key={f.key} className="grid gap-1">
                  <span className="font-mono text-xs">{f.key}</span>
                  <Input
                    value={String(draft[f.key] ?? "")}
                    placeholder={f.placeholder}
                    inputMode={f.number ? "decimal" : undefined}
                    onChange={(e) => setDraft({ ...draft, [f.key]: e.target.value })}
                    className="h-8 text-sm"
                  />
                  <span className="text-2xs text-muted-foreground">
                    {f.help}
                    {f.off && <> Off: {f.off}.</>}
                  </span>
                </label>
              ))}
            </React.Fragment>
          ))}
          <div className="grid gap-1.5">
            <span className="font-mono text-xs">limits</span>
            <span className="text-2xs text-muted-foreground">At most this many jobs of a class run at once on each machine.</span>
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
        <PageTitle title="Settings" sub="Server-wide knobs. Changes apply to the next scheduling decision; queued jobs keep their frozen spec, leased ones their frozen scheduling cost.">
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
          <div className="grid grid-cols-1 gap-5">
            {GROUPS.map((g, i) => (
              <section key={g.title}>
                <h2 className="mb-2 text-xs font-medium text-muted-foreground">{g.title}</h2>
                <div className="rounded-lg border bg-card">
                  {i === 0 && <Row k="limits" v={Object.entries(s.limits ?? {}).map(([c, n]) => `${c}: ${n}`).join(", ") || "none"} help="At most this many jobs of a class run at once on each machine." />}
                  {g.fields.map((f) => (
                    <Row key={f.key} k={f.key} v={s[f.key] == null ? `${f.placeholder} (default)` : String(s[f.key])} help={f.help} off={f.off} />
                  ))}
                </div>
              </section>
            ))}
          </div>
        )}
        {!can("admin") && <p className="mt-3 text-xs text-muted-foreground">Read only: changing settings needs an admin token.</p>}
      </div>
      {s && <EditDialog settings={s} open={editing} onOpenChange={setEditing} />}
    </Page>
  )
}
