import { Bar, BarChart, Tooltip, XAxis } from "recharts"
import { type ChartConfig, ChartContainer } from "@/components/ui/chart"
import type { HourStat } from "@/lib/api/types"

const config = {
  passed: { label: "Passed", color: "var(--chart-1)" },
  failed: { label: "Failed", color: "var(--chart-2)" },
  other: { label: "Other", color: "var(--chart-3)" },
} satisfies ChartConfig

const hourFmt = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", timeZone: "UTC" })

interface TipProps {
  active?: boolean
  payload?: { payload: HourStat }[]
}

function Tip({ active, payload }: TipProps) {
  const h = payload?.[0]?.payload
  if (!active || !h) return null
  const end = new Date(Date.parse(h.hour) + 3600_000)
  const rows: [string, number, string][] = [
    ["Passed", h.passed, "bg-chart-1"],
    ["Failed", h.failed, "bg-chart-2"],
    ["Other", h.other, "bg-chart-3"],
  ]
  return (
    <div className="min-w-36 rounded-md border bg-popover px-2.5 py-2 text-xs shadow-md shadow-black/5">
      <div className="mb-1.5 text-muted-foreground tabular">
        {hourFmt.format(new Date(h.hour))}–{hourFmt.format(end)} UTC
      </div>
      {rows.map(([label, n, dot]) => (
        <div key={label} className="flex items-center gap-2">
          <span className={`size-2 rounded-[2px] ${dot}`} />
          <span className="text-muted-foreground">{label}</span>
          <span className="ml-auto font-medium tabular">{n}</span>
        </div>
      ))}
    </div>
  )
}

/** Jobs finished per hour over the stats window, stacked passed / failed / other. */
export function FinishedSparkline({ hourly, className }: { hourly: HourStat[]; className?: string }) {
  return (
    <ChartContainer config={config} className={className ?? "aspect-auto h-6 w-[132px]"} initialDimension={{ width: 132, height: 24 }}>
      <BarChart data={hourly} margin={{ top: 0, right: 0, bottom: 0, left: 0 }} barCategoryGap={1.5}>
        <XAxis dataKey="hour" hide />
        <Tooltip content={<Tip />} cursor={{ fill: "var(--hover)" }} isAnimationActive={false} allowEscapeViewBox={{ x: true, y: true }} offset={12} wrapperStyle={{ zIndex: 50 }} />
        <Bar dataKey="passed" stackId="a" fill="var(--color-passed)" isAnimationActive={false} />
        <Bar dataKey="other" stackId="a" fill="var(--color-other)" isAnimationActive={false} />
        <Bar dataKey="failed" stackId="a" fill="var(--color-failed)" radius={[1, 1, 0, 0]} isAnimationActive={false} />
      </BarChart>
    </ChartContainer>
  )
}
