import * as React from "react"
import { useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { ArrowRightIcon, KeyRoundIcon } from "lucide-react"
import { Logo } from "@/components/app-sidebar"
import { ThemeToggle } from "@/components/theme-toggle"
import { Button } from "@/components/ui/button"
import * as api from "@/lib/api/client"
import { ApiError, setCsrf } from "@/lib/api/http"
import { sessionQuery } from "@/lib/session"

/** A local path to go to after logging in; anything else goes to the queue. */
function safeNext(next?: string) {
  if (!next || !next.startsWith("/") || next.startsWith("//") || next.startsWith("/\\") || next.startsWith("/login")) return "/"
  return next
}

export function LoginPage() {
  const { next } = useSearch({ from: "/login" })
  const navigate = useNavigate()
  const qc = useQueryClient()
  const existing = useQuery(sessionQuery)
  const [token, setToken] = React.useState("")
  const [error, setError] = React.useState<{ message: string; next?: string } | null>(null)
  const [busy, setBusy] = React.useState(false)

  React.useEffect(() => {
    if (existing.data) void navigate({ href: safeNext(next), replace: true })
  }, [existing.data, next, navigate])

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!token.trim()) {
      setError({ message: "Paste a token to log in." })
      return
    }
    setBusy(true)
    setError(null)
    try {
      const s = await api.sessionCreate(token.trim())
      setCsrf(s.csrf)
      qc.setQueryData(["session"], s)
      await navigate({ href: safeNext(next), replace: true })
    } catch (err) {
      setError(err instanceof ApiError ? { message: err.message, next: err.next } : { message: String(err) })
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="relative flex min-h-svh flex-col items-center justify-center bg-sidebar px-4">
      <div className="absolute top-3 right-3">
        <ThemeToggle />
      </div>
      <div className="w-full max-w-[360px]">
        <div className="mb-6 flex flex-col items-center gap-3 text-center">
          <Logo className="size-9" />
          <div>
            <h1 className="text-base font-semibold">Log in to Pitlane</h1>
            <p className="mt-1 text-sm text-muted-foreground">{window.location.host}</p>
          </div>
        </div>
        <form onSubmit={submit} className="rounded-xl border bg-background p-5 shadow-sm shadow-black/[0.03]">
          <label className="grid gap-1.5">
            <span className="text-xs font-medium text-foreground/90">API token</span>
            <div className="relative">
              <KeyRoundIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
              <input
                type="password"
                autoComplete="off"
                spellCheck={false}
                autoFocus
                value={token}
                onChange={(e) => setToken(e.target.value)}
                placeholder="plt_…"
                aria-invalid={!!error}
                className="h-9 w-full rounded-md border border-input bg-transparent pr-3 pl-8 font-mono text-sm outline-none placeholder:font-sans placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 aria-invalid:border-destructive"
              />
            </div>
          </label>
          {error && (
            <p role="alert" className="mt-2 text-xs text-destructive">
              {error.message}
              {error.next && <span className="text-muted-foreground"> · {error.next}</span>}
            </p>
          )}
          <Button type="submit" className="mt-4 w-full" disabled={busy}>
            Log in <ArrowRightIcon />
          </Button>
        </form>
        <p className="mt-4 text-center text-xs leading-5 text-muted-foreground">
          Use a read, submit, operate or admin token. The server prints the admin token&apos;s path at first start; create others with{" "}
          <code className="font-mono text-[0.92em] text-foreground/80">pitlane tokens create</code>.
        </p>
      </div>
    </div>
  )
}
