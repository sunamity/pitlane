import * as React from "react"
import type { Job } from "@/lib/api/types"

export interface AppActions {
  openPalette: () => void
  requestCancel: (job: Job) => void
  prioritize: (job: Job) => void
}

export const ActionsCtx = React.createContext<AppActions | null>(null)

export function useAppActions() {
  const c = React.useContext(ActionsCtx)
  if (!c) throw new Error("useAppActions outside the shell")
  return c
}
