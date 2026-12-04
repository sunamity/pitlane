import { TriangleAlertIcon } from "lucide-react"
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
