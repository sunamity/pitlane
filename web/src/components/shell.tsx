import * as React from "react"
import { Link, Outlet, useNavigate } from "@tanstack/react-router"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { ChevronRightIcon, SearchIcon } from "lucide-react"
import { toast } from "sonner"
import { ActionsCtx, type AppActions, useAppActions } from "@/components/app-actions"
import { AppSidebar } from "@/components/app-sidebar"
import { CommandPalette } from "@/components/command-palette"
import { JobName, jobLabel } from "@/components/job-name"
import { NewIssueDialog, type NewIssueDefaults } from "@/components/new-issue-dialog"
import { StatusIcon } from "@/components/status-icon"
import { ThemeToggle } from "@/components/theme-toggle"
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
import { Kbd } from "@/components/ui/kbd"
import { SidebarInset, SidebarProvider, SidebarTrigger } from "@/components/ui/sidebar"
import * as api from "@/lib/api/client"
import type { Job } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { useHotkeys } from "@/lib/hotkeys"
import { useIssueProjects } from "@/lib/issues"
import { type LiveState, useLiveEvents } from "@/lib/live"
import { SessionGate, useSession } from "@/lib/session"
import { useWorkVisible } from "@/lib/work"
import { cn } from "@/lib/utils"

function CancelDialog({ job, onClose }: { job: Job | null; onClose: () => void }) {
  const qc = useQueryClient()
  const m = useMutation({
    mutationFn: (j: Job) => api.jobsCancel(j.id),
    onSuccess: (r, j) => {
      void qc.invalidateQueries()
      const stopping = (r.stopping ?? []).length > 0
      toast(stopping ? `Stopping ${jobLabel(j)}` : `Cancelled ${jobLabel(j)}`, {
        description: stopping ? `${j.machine} was asked to stop the job.` : "Removed from the queue.",
      })
    },
    onError: (e) => toastError(e, "Cancel failed"),
  })
  const running = job?.state === "running"
  return (
    <AlertDialog open={!!job} onOpenChange={(o) => !o && onClose()}>
      <AlertDialogContent className="sm:max-w-md">
        <AlertDialogHeader>
          <AlertDialogTitle className="text-base">Cancel this job?</AlertDialogTitle>
          <AlertDialogDescription asChild>
            <div className="space-y-3 text-sm">
              {job && (
                <div className="flex items-center gap-2 rounded-md border bg-subtle px-2.5 py-2 text-foreground">
                  <StatusIcon state={job.state} />
                  <span className="min-w-0 truncate font-medium">
                    <JobName job={job} />
                  </span>
                  <span className="ml-auto shrink-0 font-mono text-xs text-muted-foreground">{job.id.slice(0, 8)}</span>
                </div>
              )}
              <p>
                {running
                  ? `${job?.machine} stops the job's containers. The job ends as cancelled and keeps its log so far.`
                  : "The job leaves the queue and never runs."}
              </p>
            </div>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel size="sm">Keep it</AlertDialogCancel>
          <AlertDialogAction size="sm" variant="destructive" onClick={() => job && m.mutate(job)}>
            {running ? "Stop and cancel" : "Cancel job"}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}

export interface Crumb {
  label: React.ReactNode
  to?: string
}

const LiveCtx = React.createContext<LiveState>("connecting")
export const useLiveState = () => React.useContext(LiveCtx)

function TopBar({ crumbs, children }: { crumbs: Crumb[]; children?: React.ReactNode }) {
  const { openPalette } = useAppActions()
  const live = useLiveState()
  return (
    <header className="flex h-11 shrink-0 items-center gap-2 border-b px-3">
      <SidebarTrigger className="-ml-1 text-muted-foreground" />
      <nav aria-label="Breadcrumb" className="flex min-w-0 items-center gap-1 text-sm">
        {crumbs.map((c, i) => (
          <React.Fragment key={i}>
            {i > 0 && <ChevronRightIcon className="size-3.5 shrink-0 text-faint" />}
            {c.to ? (
              <Link to={c.to} className={cn("truncate rounded px-1 text-muted-foreground hover:text-foreground", i === 0 && "shrink-0")}>
                {c.label}
              </Link>
            ) : (
              <span className="truncate px-1 font-medium text-foreground">{c.label}</span>
            )}
          </React.Fragment>
        ))}
      </nav>
      <div className="ml-auto flex items-center gap-1">
        {live === "offline" && <span className="mr-1 rounded-[5px] border border-st-lost/40 px-1.5 py-px text-2xs text-st-lost">Offline · reconnecting</span>}
        {children}
        <Button
          variant="outline"
          size="sm"
          onClick={openPalette}
          className="hidden h-7 w-56 justify-start gap-2 border-border bg-subtle px-2 font-normal text-muted-foreground shadow-none hover:bg-hover lg:flex dark:bg-subtle"
        >
          <SearchIcon className="size-3.5" />
          <span className="text-xs">Search or jump to…</span>
          <Kbd className="ml-auto">⌘K</Kbd>
        </Button>
        <Button variant="ghost" size="icon-sm" onClick={openPalette} className="text-muted-foreground lg:hidden" aria-label="Search">
          <SearchIcon />
        </Button>
        <ThemeToggle />
      </div>
    </header>
  )
}

/** A page: the top bar with breadcrumbs, then a scrolling body. The body scrolls down, never
 * sideways: a word too long for its line breaks rather than widen it (code blocks, tables, the
 * board and the log scroll sideways inside their own boxes). */
export function Page({ crumbs, actions, children, className }: { crumbs: Crumb[]; actions?: React.ReactNode; children: React.ReactNode; className?: string }) {
  return (
    <>
      <TopBar crumbs={crumbs}>{actions}</TopBar>
      <div className={cn("min-h-0 flex-1 overflow-y-auto wrap-break-word", className)} data-page-body>
        {children}
      </div>
    </>
  )
}

function AppFrame() {
  const [paletteOpen, setPaletteOpen] = React.useState(false)
  const [cancelJob, setCancelJob] = React.useState<Job | null>(null)
  const [newIssue, setNewIssue] = React.useState<NewIssueDefaults | null>(null)
  const navigate = useNavigate()
  const qc = useQueryClient()
  const live = useLiveEvents()
  const { can } = useSession()
  const workVisible = useWorkVisible()
  const issuesVisible = (useIssueProjects()?.length ?? 0) > 0
  const canFile = issuesVisible && can("submit")

  const actions = React.useMemo<AppActions>(
    () => ({
      newIssue: canFile ? (d) => setNewIssue({ ...d }) : undefined,
      openPalette: () => setPaletteOpen(true),
      requestCancel: (j) => setCancelJob(j),
      prioritize: (j) => {
        api
          .jobsPrioritize(j.id)
          .then(() => {
            void qc.invalidateQueries()
            toast(`Moved ${jobLabel(j)} to the front of the queue`)
          })
          .catch((e) => toastError(e, "Prioritize failed"))
      },
    }),
    [qc, canFile],
  )

  useHotkeys([
    { keys: "mod+k", handler: () => setPaletteOpen((o) => !o) },
    { keys: "g q", handler: () => navigate({ to: "/" }) },
    { keys: "g o", handler: () => navigate({ to: "/approvals" }) },
    ...(workVisible ? [{ keys: "g w", handler: () => navigate({ to: "/work" }) }] : []),
    ...(issuesVisible ? [{ keys: "g i", handler: () => navigate({ to: "/issues" }) }] : []),
    { keys: "g a", handler: () => navigate({ to: "/agents" }) },
    { keys: "g m", handler: () => navigate({ to: "/machines" }) },
    { keys: "g p", handler: () => navigate({ to: "/projects" }) },
    { keys: "g e", handler: () => navigate({ to: "/events" }) },
    { keys: "g s", handler: () => navigate({ to: "/settings" }) },
    ...(can("admin") ? [{ keys: "g u", handler: () => navigate({ to: "/usage" }) }, { keys: "g t", handler: () => navigate({ to: "/tokens" }) }] : []),
  ], [can, workVisible, issuesVisible])

  return (
    <LiveCtx.Provider value={live}>
      <ActionsCtx.Provider value={actions}>
        <SidebarProvider className="h-svh overflow-hidden">
          <AppSidebar live={live} />
          <SidebarInset className="min-w-0 overflow-hidden md:h-[calc(100svh-1rem)]">
            <Outlet />
          </SidebarInset>
        </SidebarProvider>
        <CommandPalette open={paletteOpen} onOpenChange={setPaletteOpen} />
        <CancelDialog job={cancelJob} onClose={() => setCancelJob(null)} />
        {canFile && <NewIssueDialog defaults={newIssue} onClose={() => setNewIssue(null)} />}
      </ActionsCtx.Provider>
    </LiveCtx.Provider>
  )
}

export function Shell() {
  return (
    <SessionGate>
      <AppFrame />
    </SessionGate>
  )
}
