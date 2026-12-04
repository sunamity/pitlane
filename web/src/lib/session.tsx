import * as React from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { useNavigate, useRouterState } from "@tanstack/react-router"
import * as api from "@/lib/api/client"
import { ApiError, onUnauthorized, setCsrf } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import { scopeAllows, type Job, type SessionInfo } from "@/lib/api/types"

interface SessionCtx {
  session: SessionInfo
  /** Whether the logged-in token's scopes allow an operation needing `scope`. */
  can: (scope: "submit" | "operate" | "admin") => boolean
  /** Cancelling: operate scope, or the job's own submitter. */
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
  const { data, isPending, error } = useQuery(sessionQuery)
  // What the token may do comes from session.me (GET /v1/me), the server's own view of the caller.
  const me = useQuery({ ...q.me(), enabled: !!data })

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
    if (!data || !me.data) return null
    const scopes = me.data.scopes ?? []
    const can = (scope: string) => scopeAllows(scopes, scope)
    return {
      session: { ...data, user: me.data.name, scopes },
      can,
      canCancel: (j) => can("operate") || j.submitted_by === data.user,
      logout: async () => {
        try {
          await api.sessionDelete()
        } finally {
          setCsrf("")
          qc.clear()
          qc.setQueryData(["session"], null)
        }
      },
    }
  }, [data, me.data, qc])

  // A 401 from /v1/me is the session ending (the listener above sends the browser to log in).
  const fatal = error ?? (me.error && !(me.error instanceof ApiError && me.error.status === 401) ? me.error : null)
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
