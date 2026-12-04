import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { Skeleton } from "@/components/ui/skeleton"
import { q } from "@/lib/api/queries"
import { formatBytes, formatDateTime } from "@/lib/format"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

const RANGES = [
  { key: "7", label: "7 days" },
  { key: "30", label: "30 days" },
  { key: "90", label: "90 days" },
]

const hours = (s: number) => (s / 3600 >= 100 ? Math.round(s / 3600).toLocaleString("en-US") : (s / 3600).toFixed(1))

function Row({ label, value, help }: { label: string; value: string; help: string }) {
  return (
    <div className="grid gap-1 border-b border-border/60 px-4 py-3 last:border-0 sm:grid-cols-[200px_minmax(0,1fr)_auto] sm:items-baseline sm:gap-4">
      <span className="text-sm">{label}</span>
      <span className="text-xs text-muted-foreground">{help}</span>
      <span className="text-sm font-medium tabular sm:text-right">{value}</span>
    </div>
  )
}

export function UsagePage() {
  const { can } = useSession()
  const [days, setDays] = React.useState("30")
  // A whole-minute timestamp, so the query key is stable while the page is open.
  const from = React.useMemo(() => new Date(Math.floor(Date.now() / 60_000) * 60_000 - Number(days) * 86_400_000).toISOString(), [days])
  const usage = useQuery({ ...q.usage(from), enabled: can("admin") })
  const u = usage.data
  return (
    <Page crumbs={[{ label: "Admin" }, { label: "Usage" }]}>
      <div className="mx-auto max-w-[920px] px-4 py-5 md:px-6">
        <PageTitle title="Usage" sub={u ? `Finished jobs from ${formatDateTime(u.since)} to ${formatDateTime(u.until)}` : "Resources used by finished jobs."}>
          <div className="flex rounded-md border p-0.5" role="tablist" aria-label="Range">
            {RANGES.map((r) => (
              <button
                key={r.key}
                type="button"
                role="tab"
                aria-selected={days === r.key}
                onClick={() => setDays(r.key)}
                className={cn("h-6 rounded-[5px] px-2.5 text-xs", days === r.key ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:text-foreground")}
              >
                {r.label}
              </button>
            ))}
          </div>
        </PageTitle>
        {!can("admin") ? (
          <p className="py-16 text-center text-sm text-muted-foreground">Usage needs an admin token.</p>
        ) : usage.isError ? (
          <LoadError error={usage.error} what="usage" />
        ) : !u ? (
          <Skeleton className="h-72 rounded-lg" />
        ) : (
          <div className="rounded-lg border bg-card">
            <Row label="Jobs" value={u.jobs.toLocaleString("en-US")} help="Finished in the range, any state." />
            <Row label="Job hours" value={`${hours(u.job_seconds)} h`} help="Wall-clock run time, all jobs." />
            <Row label="CPU hours" value={`${hours(u.cpu_seconds)} h`} help="Declared CPUs × run time." />
            <Row label="Memory GiB-hours" value={`${hours(u.gib_seconds)} GiB·h`} help="Declared memory × run time." />
            <Row label="Logs" value={formatBytes(u.log_bytes)} help="Bytes of job logs stored." />
            <Row label="Machines" value={String(u.machines)} help="Machines that ran at least one of these jobs." />
          </div>
        )}
      </div>
    </Page>
  )
}
