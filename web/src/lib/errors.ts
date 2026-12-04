import { toast } from "sonner"
import { ApiError } from "@/lib/api/http"

/** Shows an API error as a toast: its message, and its `next` hint when there is one. */
export function toastError(err: unknown, title?: string, id?: string) {
  if (err instanceof ApiError) {
    toast.error(title ?? err.message, {
      id,
      description: title ? `${err.message}${err.next ? ` · Next: ${err.next}` : ""}` : err.next ? `Next: ${err.next}` : undefined,
    })
    return
  }
  toast.error(title ?? "Something went wrong", { id, description: err instanceof Error ? err.message : String(err) })
}
