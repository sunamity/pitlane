import { cn, scrollBox } from "@/lib/utils"

/** The dense list-table used on the admin pages: hairline rows, muted header, no zebra. */
export function DataTable({ head, label, children, className }: { head: React.ReactNode[]; label: string; children: React.ReactNode; className?: string }) {
  return (
    <div tabIndex={0} role="region" aria-label={label} className={cn("overflow-x-auto rounded-lg border bg-card", scrollBox, className)} data-scroll-x>
      <table className="w-full text-sm">
        <thead>
          <tr className="border-b">
            {head.map((h, i) => (
              <th key={i} className="h-8 px-3 text-left text-xs font-medium whitespace-nowrap text-muted-foreground first:pl-4 last:pr-4">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="[&_td]:h-10 [&_td]:px-3 [&_td]:whitespace-nowrap [&_td:first-child]:pl-4 [&_td:last-child]:pr-4 [&_tr]:border-b [&_tr]:border-border/60 [&_tr:last-child]:border-0 [&_tr:hover]:bg-hover">
          {children}
        </tbody>
      </table>
    </div>
  )
}

export function PageTitle({ title, sub, children }: { title: string; sub?: React.ReactNode; children?: React.ReactNode }) {
  return (
    <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
      <div>
        <h1 className="text-base font-semibold">{title}</h1>
        {sub && <p className="mt-0.5 text-sm text-muted-foreground">{sub}</p>}
      </div>
      {children}
    </div>
  )
}
