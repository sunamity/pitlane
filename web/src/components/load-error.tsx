import type * as React from "react"
import { TriangleAlertIcon, type LucideIcon } from "lucide-react"
import { ApiError } from "@/lib/api/http"

/** In place of a page's content when its read failed (the toast says so too). */
export function LoadError({ error, what }: { error: unknown; what: string }) {
  return (
    <div role="alert" className="flex flex-col items-center gap-1.5 rounded-lg border border-dashed px-6 py-14 text-center">
      <TriangleAlertIcon className="size-5 text-st-lost" />
      <p className="text-sm font-medium">Could not load {what}</p>
      <p className="max-w-md text-sm text-muted-foreground">
        {error instanceof Error ? error.message : String(error)}
        {error instanceof ApiError && error.next ? ` · Next: ${error.next}` : ""}
      </p>
    </div>
  )
}

/** In place of a list with nothing in it: an icon, a line saying so, and what to do about it. */
export function EmptyState({ icon: Icon, title, children }: { icon: LucideIcon; title: string; children?: React.ReactNode }) {
  return (
    <div className="flex flex-col items-center gap-2 rounded-lg border border-dashed px-6 py-16 text-center">
      <Icon className="size-6 text-faint" />
      <p className="text-sm font-medium">{title}</p>
      {children}
    </div>
  )
}
