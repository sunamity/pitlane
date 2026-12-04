import * as React from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { useNavigate, useRouterState } from "@tanstack/react-router"
import * as api from "@/lib/api/client"
import { ApiError, onUnauthorized, setCsrf } from "@/lib/api/http"
import { scopeAllows, type Job, type SessionInfo } from "@/lib/api/types"

interface SessionCtx {
  session: SessionInfo
  /** Whether the logged-in scopes allow an operation needing `scope`. */
  can: (scope: "read" | "submit" | "operate" | "admin") => boolean
  /** Cancelling: operate scope, or the job's own submitter with submit scope (never read). */
  canCancel: (job: Job) => boolean
  logout: () => Promise<void>
}

const Ctx = React.createContext<SessionCtx | null>(null)

export function useSession() {
  const c = React.useContext(Ctx)
  if (!c) throw new Error("useSession outside SessionGate")
  return c
}

export const sessionQuery = {
  queryKey: ["session"],
  queryFn: async () => {
    try {
      const s = await api.sessionGet()
      setCsrf(s.csrf)
      return s
    } catch (e) {
      if (e instanceof ApiError && e.status === 401) return null
      throw e
    }
  },
  staleTime: 5 * 60_000,
  retry: false,
} as const


/** Renders children only with a valid session; otherwise sends the browser to /login. */
export function SessionGate({ children }: { children: React.ReactNode }) {
  const qc = useQueryClient()
  const navigate = useNavigate()
  const href = useRouterState({ select: (s) => s.location.href })
  // session.get is the server's view of this browser's caller: who, with what scopes, via what.
  const { data, isPending, error } = useQuery(sessionQuery)

  React.useEffect(
    () =>
      onUnauthorized(() => {
        qc.setQueryData(["session"], null)
      }),
    [qc],
  )
  React.useEffect(() => {
    // The gate stays mounted for a moment after leaving: don't redirect again from /login.
    if (!isPending && data === null && !href.startsWith("/login")) {
      const next = href !== "/" ? href : undefined
      void navigate({ to: "/login", search: { next }, replace: true })
    }
  }, [isPending, data, href, navigate])

  const value = React.useMemo<SessionCtx | null>(() => {
    if (!data) return null
    const scopes = data.scopes ?? []
    const can = (scope: string) => scopeAllows(scopes, scope)
    const user = data.user
    return {
      session: { ...data, scopes },
      can,
      canCancel: (j) => can("operate") || (can("submit") && j.submitted_by === user),
      logout: async () => {
        // A proxy's login (e.g. Cloudflare Access) ends at the proxy; there is no session here.
        if (data.logout_url) {
          window.location.assign(data.logout_url)
          return
        }
        try {
          await api.sessionDelete()
        } finally {
          setCsrf("")
          qc.clear()
          qc.setQueryData(["session"], null)
        }
      },
    }
  }, [data, qc])

  const fatal = error
  if (fatal instanceof ApiError && fatal.status === 403) {
    // Signed in at the proxy, but serve.yaml gives this person no scope.
    return (
      <div role="alert" className="flex h-svh flex-col items-center justify-center gap-1 bg-background p-6 text-center text-sm">
        <p className="font-medium">No access to this Pitlane server</p>
        <p className="max-w-md text-muted-foreground">{fatal.message}</p>
      </div>
    )
  }
  if (fatal) {
    return (
      <div className="flex h-svh items-center justify-center bg-background p-6 text-sm text-muted-foreground">
        Cannot reach the server: {(fatal as Error).message}
      </div>
    )
  }
  if (!value) return <div className="h-svh bg-sidebar" />
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>
}
