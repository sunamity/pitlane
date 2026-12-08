import * as React from "react"
import type { Job } from "@/lib/api/types"

export interface AppActions {
  openPalette: () => void
  requestCancel: (job: Job) => void
  prioritize: (job: Job) => void
  /** Opens the New issue dialog (for a project, in a status); undefined for a login that cannot
   * file issues. */
  newIssue?: (defaults?: { project?: string; status?: string }) => void
}

export const ActionsCtx = React.createContext<AppActions | null>(null)

export function useAppActions() {
  const c = React.useContext(ActionsCtx)
  if (!c) throw new Error("useAppActions outside the shell")
  return c
}
