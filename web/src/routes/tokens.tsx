import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { KeyRoundIcon, PlusIcon, Trash2Icon, TriangleAlertIcon } from "lucide-react"
import { toast } from "sonner"
import { Avatar, CopyButton } from "@/components/bits"
import { LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { DataTable, PageTitle } from "@/components/simple-table"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Skeleton } from "@/components/ui/skeleton"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { Token } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatDateTime } from "@/lib/format"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

const SCOPES = [
  { key: "submit", help: "Run, wait and read jobs; cancel its own" },
  { key: "operate", help: "Also cancel and prioritize any job, drain machines" },
  { key: "admin", help: "Also projects, settings, tokens and machines" },
]

function CreateDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (o: boolean) => void }) {
  const qc = useQueryClient()
  const [name, setName] = React.useState("")
  const [scope, setScope] = React.useState("submit")
  const [error, setError] = React.useState<ApiError | null>(null)
  const create = useMutation({
    mutationFn: () => api.tokensCreate(name.trim(), [scope]),
    onMutate: () => setError(null),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["tokens"] }),
    onError: (e) => setError(e instanceof ApiError ? e : new ApiError(0, { code: "error", message: String(e) })),
  })
  React.useEffect(() => {
    if (!open) {
      create.reset()
      setName("")
      setScope("submit")
      setError(null)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  const tok = create.data
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] sm:max-w-md">
        <DialogHeader>
          <DialogTitle className="text-base">{tok ? `Token ${tok.name} created` : "New token"}</DialogTitle>
          <DialogDescription>{tok ? "Copy it now: it is shown only once and cannot be read again." : "For a person, an agent or an adapter. Give it the least scope it needs."}</DialogDescription>
        </DialogHeader>
        {tok ? (
          <div className="grid gap-2">
            <div className="flex items-center gap-2 rounded-md border bg-subtle px-3 py-2">
              <code className="min-w-0 flex-1 font-mono text-xs break-all" data-testid="token-secret">
                {tok.token}
              </code>
              <CopyButton text={tok.token ?? ""} label="Copy token" message="Token copied" size="icon-sm" />
            </div>
            <p className="flex items-start gap-1.5 text-2xs text-muted-foreground">
              <TriangleAlertIcon className="mt-px size-3 shrink-0 text-st-lost" />
              Use it with <code className="font-mono">pitlane login --token …</code>, PITLANE_TOKEN, or this login page.
            </p>
          </div>
        ) : (
          <div className="grid gap-3">
            <label className="grid gap-1.5">
              <span className="text-xs font-medium">Name</span>
              <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="e.g. ci, review-agent, alice" className="h-8 text-sm" autoFocus />
            </label>
            <div className="grid gap-1.5" role="radiogroup" aria-label="Scope">
              <span className="text-xs font-medium">Scope</span>
              {SCOPES.map((s) => (
                <button
                  key={s.key}
                  type="button"
                  role="radio"
                  aria-checked={scope === s.key}
                  onClick={() => setScope(s.key)}
                  className={cn("flex items-center gap-3 rounded-md border px-3 py-2 text-left", scope === s.key ? "border-brand/50 bg-brand/5" : "hover:bg-hover")}
                >
                  <span className={cn("size-3 rounded-full border", scope === s.key && "border-4 border-brand")} />
                  <span className="grid">
                    <span className="text-sm font-medium">{s.key}</span>
                    <span className="text-2xs text-muted-foreground">{s.help}</span>
                  </span>
                </button>
              ))}
            </div>
            {error && (
              <p role="alert" className="text-xs text-destructive">
                {error.message}
                {error.next && <span className="text-muted-foreground"> · Next: {error.next}</span>}
              </p>
            )}
          </div>
        )}
        <DialogFooter>
          {tok ? (
            <Button size="sm" onClick={() => onOpenChange(false)}>
              Done
            </Button>
          ) : (
            <>
              <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
                Cancel
              </Button>
              <Button size="sm" disabled={!name.trim() || create.isPending} onClick={() => create.mutate()}>
                Create token
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function TokensPage() {
  const now = useNow(60_000)
  const qc = useQueryClient()
  const { session, can } = useSession()
  const tokens = useQuery({ ...q.tokens(), enabled: can("admin") })
  const [creating, setCreating] = React.useState(false)
  const [revoking, setRevoking] = React.useState<Token | null>(null)
  const revoke = useMutation({
    mutationFn: (name: string) => api.tokensRevoke(name),
    onSuccess: (_, name) => {
      void qc.invalidateQueries({ queryKey: ["tokens"] })
      toast(`Revoked ${name}`, { description: "Its sessions ended too." })
    },
    onError: (e) => toastError(e, "Revoke failed"),
  })
  if (!can("admin")) {
    return (
      <Page crumbs={[{ label: "Admin" }, { label: "Tokens" }]}>
        <p className="py-24 text-center text-sm text-muted-foreground">Tokens need an admin token.</p>
      </Page>
    )
  }
  return (
    <Page crumbs={[{ label: "Admin" }, { label: "Tokens" }]}>
      <div className="mx-auto max-w-[920px] px-4 py-5 md:px-6">
        <PageTitle title="Tokens" sub="API tokens for people, agents and adapters. Secrets are shown once, at creation. Machine tokens are not listed.">
          <Button size="sm" onClick={() => setCreating(true)}>
            <PlusIcon /> New token
          </Button>
        </PageTitle>
        {tokens.isError ? (
          <LoadError error={tokens.error} what="tokens" />
        ) : tokens.isPending ? (
          <Skeleton className="h-48 rounded-lg" />
        ) : (
          <DataTable head={["Name", "Scope", "Created", ""]} label="Tokens">
            {(tokens.data ?? []).map((t) => (
              <tr key={t.name}>
                <td>
                  <span className="flex items-center gap-2 font-medium">
                    <Avatar name={t.name} /> {t.name}
                    {t.name === session.user && <span className="rounded-[4px] border px-1 text-2xs font-normal text-muted-foreground">you</span>}
                  </span>
                </td>
                <td>
                  <span className="rounded-[4px] border px-1.5 py-px text-2xs">{(t.scopes ?? []).join(", ")}</span>
                </td>
                <td className="text-xs text-muted-foreground tabular" title={formatDateTime(t.created_at)}>
                  {formatAgo(t.created_at, now)}
                </td>
                <td className="w-10 text-right">
                  <Button variant="ghost" size="icon-xs" className="text-muted-foreground hover:text-destructive" aria-label={`Revoke ${t.name}`} onClick={() => setRevoking(t)}>
                    <Trash2Icon />
                  </Button>
                </td>
              </tr>
            ))}
          </DataTable>
        )}
        <p className="mt-3 flex items-center gap-1.5 text-xs text-muted-foreground">
          <KeyRoundIcon className="size-3" /> Revoking a token ends its web sessions at once.
        </p>
      </div>
      <CreateDialog open={creating} onOpenChange={setCreating} />
      <AlertDialog open={!!revoking} onOpenChange={(o) => !o && setRevoking(null)}>
        <AlertDialogContent className="sm:max-w-md">
          <AlertDialogHeader>
            <AlertDialogTitle className="text-base">Revoke {revoking?.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              Anything using this token stops working at once{revoking?.name === session.user ? ", including this browser session" : ""}. Its jobs keep running.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel size="sm">Keep it</AlertDialogCancel>
            <AlertDialogAction size="sm" variant="destructive" onClick={() => revoking && revoke.mutate(revoking.name)}>
              Revoke token
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Page>
  )
}
