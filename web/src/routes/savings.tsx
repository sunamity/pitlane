import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Line, LineChart, ReferenceLine, Tooltip, XAxis, YAxis } from "recharts"
import { LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { type ChartConfig, ChartContainer } from "@/components/ui/chart"
import { Skeleton } from "@/components/ui/skeleton"
import { q } from "@/lib/api/queries"
import type { Savings, SavingsProvider } from "@/lib/api/types"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

const RANGES = [
  { key: "30", label: "30 days" },
  { key: "all", label: "Lifetime" },
] as const

const chartConfig = { saved: { label: "Saved", color: "var(--foreground)" } } satisfies ChartConfig

const dayFmt = new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short", timeZone: "UTC" })
const day = (d: string) => dayFmt.format(new Date(`${d}T00:00:00Z`))

function money(v: number, cur: string, digits = 2) {
  return new Intl.NumberFormat("en-US", { style: "currency", currency: cur, minimumFractionDigits: digits, maximumFractionDigits: digits }).format(v)
}

function Segmented<T extends string>({ label, value, options, onChange }: { label: string; value: T; options: readonly { key: T; label: string }[]; onChange: (v: T) => void }) {
  return (
    <div className="flex rounded-md border p-0.5" role="tablist" aria-label={label}>
      {options.map((o) => (
        <button
          key={o.key}
          type="button"
          role="tab"
          aria-selected={value === o.key}
          onClick={() => onChange(o.key)}
          className={cn("h-6 rounded-[5px] px-2.5 text-xs whitespace-nowrap", value === o.key ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:text-foreground")}
        >
          {o.label}
        </button>
      ))}
    </div>
  )
}

interface Point {
  day: string
  saved: number // cumulative, net of the machines' cost
  cost: number // the day's hosted cost
  own: number // the day's machine cost
  jobs: number
}

function Tip({ active, payload, cur }: { active?: boolean; payload?: { payload: Point }[]; cur: string }) {
  const p = payload?.[0]?.payload
  if (!active || !p) return null
  return (
    <div className="min-w-44 rounded-md border bg-popover px-2.5 py-2 text-xs shadow-md shadow-black/5">
      <div className="mb-1 text-muted-foreground">{day(p.day)}</div>
      <div className="flex gap-3">
        <span className="text-muted-foreground">Saved to date</span>
        <span className="ml-auto font-medium tabular">{money(p.saved, cur)}</span>
      </div>
      <div className="flex gap-3">
        <span className="text-muted-foreground">
          {p.jobs.toLocaleString("en-US")} {p.jobs === 1 ? "run" : "runs"} that day
        </span>
        <span className="ml-auto tabular">{money(p.cost, cur)}</span>
      </div>
      {p.own > 0 && (
        <div className="flex gap-3">
          <span className="text-muted-foreground">Machines that day</span>
          <span className="ml-auto tabular">−{money(p.own, cur)}</span>
        </div>
      )}
    </div>
  )
}

function Curve({ s, p }: { s: Savings; p: SavingsProvider }) {
  const points = React.useMemo(() => {
    let sum = 0
    return s.days.map((d): Point => {
      const cost = d.costs[p.name] ?? 0
      sum += cost - d.own_cost
      return { day: d.day, saved: sum, cost, own: d.own_cost, jobs: d.jobs }
    })
  }, [s, p.name])
  if (points.length < 2) return null
  const negative = points.some((x) => x.saved < 0)
  return (
    <ChartContainer config={chartConfig} className="aspect-auto h-36 w-full">
      <LineChart data={points} margin={{ top: 8, right: 6, bottom: 0, left: 6 }} accessibilityLayer>
        <XAxis dataKey="day" tickLine={false} axisLine={false} tickMargin={6} interval="preserveStartEnd" minTickGap={48} tickFormatter={day} className="text-2xs" />
        <YAxis hide domain={negative ? ["auto", "auto"] : [0, "auto"]} />
        {negative && <ReferenceLine y={0} stroke="var(--border)" />}
        <Tooltip cursor={{ stroke: "var(--border)" }} content={<Tip cur={s.currency} />} />
        <Line dataKey="saved" type="monotone" stroke="var(--color-saved)" strokeWidth={2} dot={false} activeDot={{ r: 4 }} isAnimationActive={false} />
      </LineChart>
    </ChartContainer>
  )
}

function Machines({ s, p }: { s: Savings; p: SavingsProvider }) {
  const top = Math.max(...p.machines.map((m) => m.cost), 0)
  const own = new Map(s.own_costs.map((o) => [o.machine, o]))
  if (p.machines.length === 0) return null
  return (
    <div className="mt-5 border-t pt-4">
      <h2 className="mb-2 text-xs text-muted-foreground">By machine: what its runs would have cost</h2>
      {p.machines.map((m) => {
        const o = own.get(m.machine)
        return (
          <div key={m.machine} className="grid grid-cols-[minmax(0,180px)_minmax(0,1fr)_5.5rem_7.5rem] items-center gap-3 py-1 text-sm">
            <span className="truncate">{m.machine}</span>
            <div className="h-1.5 rounded-full bg-meter-track">
              <div className="h-1.5 rounded-full bg-meter" style={{ width: `${top > 0 ? Math.max((m.cost / top) * 100, 0.5) : 0}%` }} />
            </div>
            <span className="text-right tabular">{money(m.cost, s.currency)}</span>
            <span className="text-right text-xs text-muted-foreground tabular">{o ? `costs you ${money(o.cost, s.currency)}` : "free"}</span>
          </div>
        )
      })}
      {p.runners.length > 0 && (
        <p className="mt-3 text-xs text-muted-foreground tabular">
          Priced as{" "}
          {p.runners
            .map((r) => `${r.name} (${r.jobs.toLocaleString("en-US")} runs × ${money(r.per_minute, s.currency, 4)}/min)`)
            .join(", ")}
          .
        </p>
      )}
    </div>
  )
}

export function SavingsPage() {
  const { can } = useSession()
  const [range, setRange] = React.useState<"30" | "all">("all")
  const [provider, setProvider] = React.useState<string>()
  const from = React.useMemo(() => (range === "all" ? undefined : new Date(Math.floor(Date.now() / 60_000) * 60_000 - 30 * 86_400_000).toISOString()), [range])
  const report = useQuery({ ...q.savings(from), enabled: can("admin") })
  const s = report.data
  const p = s?.providers.find((x) => x.name === provider) ?? s?.providers[0]
  const options = React.useMemo(() => (s?.providers ?? []).map((x) => ({ key: x.name, label: x.name })), [s])
  return (
    <Page crumbs={[{ label: "Admin" }, { label: "Savings" }]}>
      <div className="mx-auto max-w-[920px] px-4 py-5 md:px-6">
        <PageTitle title="Savings" sub="What your runs would have cost on hosted runners, less what your machines cost.">
          <Segmented label="Range" value={range} options={RANGES} onChange={setRange} />
        </PageTitle>
        {!can("admin") ? (
          <p className="py-16 text-center text-sm text-muted-foreground">Savings needs an admin token.</p>
        ) : report.isError ? (
          <LoadError error={report.error} what="savings" />
        ) : !s || !p ? (
          <Skeleton className="h-96 rounded-lg" />
        ) : (
          <div className="rounded-lg border bg-card p-4 md:p-5">
            <div className="mb-4 overflow-x-auto">
              <Segmented label="Provider" value={p.name} options={options} onChange={setProvider} />
            </div>
            <div className="mb-1 text-xs text-muted-foreground">{s.own_cost > 0 ? "Saved" : "Would have cost"} against {p.name}</div>
            <div className={cn("text-4xl font-semibold tracking-tight tabular", p.saved < 0 && "text-muted-foreground")}>{money(p.saved, s.currency)}</div>
            <p className="mt-2 max-w-[68ch] text-sm text-muted-foreground">
              {s.jobs.toLocaleString("en-US")} runs ({s.minutes.toLocaleString("en-US")} min) {s.lifetime ? "since" : "from"} {day(s.since.slice(0, 10))} would have cost{" "}
              <span className="text-foreground tabular">{money(p.cost, s.currency)}</span> on {p.name}
              {s.own_cost > 0 && (
                <>
                  ; your machines cost <span className="text-foreground tabular">{money(s.own_cost, s.currency)}</span>
                </>
              )}
              . {money(p.per_month, s.currency, 0)} a month at the last 7 days' rate.
            </p>
            <div className="mt-4">
              <Curve s={s} p={p} />
            </div>
            <Machines s={s} p={p} />
            <p className="mt-4 text-2xs text-muted-foreground">
              Each run is priced at the smallest runner with its declared CPUs and memory, minutes rounded up.
              {s.prices_checked && ` List prices checked ${s.prices_checked}.`} Change prices and machine costs with <code className="font-mono">pitlane savings</code>.
            </p>
            {s.warnings?.map((w) => (
              <p key={w} className="mt-1 text-2xs text-muted-foreground">
                {w}
              </p>
            ))}
          </div>
        )}
      </div>
    </Page>
  )
}
