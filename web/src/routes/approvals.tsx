import * as React from "react"
import { useNavigate, useRouterState, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { CheckCircle2Icon, FolderGit2Icon, InboxIcon } from "lucide-react"
import { ApprovalCard } from "@/components/approval-card"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { useSession } from "@/lib/session"
import { cn, scrollBox } from "@/lib/utils"
import { FilterChip } from "@/routes/queue"

const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)

export interface ApprovalsSearch {
  tab?: "decided" | "all"
  project?: string
}

const code = "rounded-[4px] bg-muted px-1 font-mono text-[0.92em]"

/** How agents ask, for the empty state. */
function HowTo() {
  return (
    <div className="mx-auto w-full max-w-lg space-y-2 text-left text-sm text-muted-foreground">
      <p>An agent attaches screenshots (light and dark, before and after), a video or a preview link, then asks:</p>
      <pre tabIndex={0} role="region" aria-label="Commands" className={cn("overflow-x-auto rounded-md border bg-subtle px-3 py-2 font-mono text-xs leading-5 text-foreground", scrollBox)}>{`pitlane attach --pr 42 --image after-light.png --variant light --role after
pitlane attach --pr 42 --image after-dark.png --variant dark --role after
pitlane request-approval --pr 42 --summary "New empty state"
pitlane approvals --pr 42 --wait   # 0 approved · 3 changes requested`}</pre>
      <p>
        The same tools exist over MCP (<code className={code}>approvals_attach</code>, <code className={code}>approvals_request</code>,{" "}
        <code className={code}>approvals_wait</code>). A pull request with the project&apos;s <code className={code}>vcs.approval_label</code> asks too.
      </p>
    </div>
  )
}

export function ApprovalsPage() {
  const search = useSearch({ from: "/app/approvals" })
  const navigate = useNavigate({ from: "/approvals" })
  const hash = useRouterState({ select: (s) => s.location.hash })
  const set = (patch: Partial<ApprovalsSearch>) => navigate({ search: (s) => ({ ...s, ...patch }), replace: true })
  const now = useNow(15_000)
  const { can, session } = useSession()
  // Deciding takes the operate scope and a person's own login: where Cloudflare Access is set up,
  // its identity, never a session opened with a token.
  const canDecide = can("operate") && !!session.people
  const decideNote = !can("operate") ? "Deciding needs the operate scope" : canDecide ? null : cap(session.decide_hint || "decide in the web UI")
  const tab = search.tab ?? "pending"
  const pending = useQuery(q.approvals())
  const past = useQuery({ ...q.approvals(search.tab ?? "decided"), enabled: !!search.tab })
  const list = search.tab ? past : pending
  const all = list.data ?? []
  const projects = [...new Set([...(pending.data ?? []), ...(past.data ?? [])].map((a) => a.project))].sort()
  const shown = search.project ? all.filter((a) => a.project === search.project) : all
  const pendingCount = (pending.data ?? []).filter((a) => !search.project || a.project === search.project).length

  // A link to one approval (the Work page's lane) scrolls to it once it is there.
  React.useEffect(() => {
    if (!hash || !list.data) return
    document.getElementById(hash)?.scrollIntoView({ block: "start" })
  }, [hash, list.data])

  return (
    <Page crumbs={[{ label: "Approvals" }]}>
      <div className="flex min-h-full flex-col">
        <div className="flex flex-wrap items-center gap-2 border-b px-3 py-1.5 md:px-4">
          <Tabs value={tab} onValueChange={(v) => set({ tab: v === "decided" || v === "all" ? v : undefined })}>
            <TabsList className="h-7" aria-label="Approvals">
              <TabsTrigger value="pending" className="gap-1.5 px-2 text-xs">
                Pending <span className="tabular text-muted-foreground">{pendingCount}</span>
              </TabsTrigger>
              <TabsTrigger value="decided" className="px-2 text-xs">
                Decided
              </TabsTrigger>
              <TabsTrigger value="all" className="px-2 text-xs">
                All
              </TabsTrigger>
            </TabsList>
          </Tabs>
          {projects.length > 1 && (
            <FilterChip icon={FolderGit2Icon} label="Project" value={search.project} onClear={() => set({ project: undefined })}>
              <DropdownMenuRadioGroup value={search.project ?? ""} onValueChange={(v) => set({ project: v || undefined })}>
                <DropdownMenuRadioItem value="">All projects</DropdownMenuRadioItem>
                <DropdownMenuSeparator />
                {projects.map((p) => (
                  <DropdownMenuRadioItem key={p} value={p}>
                    {p}
                  </DropdownMenuRadioItem>
                ))}
              </DropdownMenuRadioGroup>
            </FilterChip>
          )}
          {decideNote && (
            <span className="ml-auto text-2xs text-faint" data-decide-elsewhere={can("operate") || undefined}>
              {decideNote}
            </span>
          )}
        </div>

        <div className="mx-auto w-full max-w-3xl flex-1 space-y-3 py-0 md:space-y-4 md:p-5" data-approvals={tab}>
          {list.isError ? (
            <div className="p-4 md:p-0">
              <LoadError error={list.error} what="approvals" />
            </div>
          ) : list.isPending ? (
            <div className="space-y-3 p-4 md:p-0">
              {Array.from({ length: 2 }, (_, i) => (
                <Skeleton key={i} className="h-72 w-full rounded-xl" />
              ))}
            </div>
          ) : shown.length === 0 ? (
            <div className="p-4 md:p-0">
              {search.tab ? (
                <EmptyState icon={CheckCircle2Icon} title={tab === "decided" ? "Nothing decided yet" : "No approvals yet"} />
              ) : (
                <EmptyState icon={InboxIcon} title="Nothing waits for approval">
                  <HowTo />
                </EmptyState>
              )}
            </div>
          ) : (
            shown.map((a) => <ApprovalCard key={`${a.project}/${a.subject}`} a={a} now={now} canDecide={canDecide} canWithdraw={can("admin")} />)
          )}
        </div>
      </div>
    </Page>
  )
}
