import * as React from "react"
import { jobLabel } from "@/components/job-name"
import { useNavigate } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import {
  CircleCheckBigIcon,
  CircleDotIcon,
  ActivityIcon,
  ArrowRightIcon,
  BanIcon,
  BotIcon,
  BoxIcon,
  CopyIcon,
  FolderGit2Icon,
  GaugeIcon,
  GitPullRequestIcon,
  KeyRoundIcon,
  ListIcon,
  MonitorIcon,
  MoonIcon,
  PlusIcon,
  ServerIcon,
  SettingsIcon,
  SunIcon,
} from "lucide-react"
import { Command as CommandPrimitive } from "cmdk"
import { useAppActions } from "@/components/app-actions"
import { StatusIcon } from "@/components/status-icon"
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "@/components/ui/dialog"
import { Kbd } from "@/components/ui/kbd"
import { useCopy } from "@/components/bits"
import { q } from "@/lib/api/queries"
import { isActive, type Job } from "@/lib/api/types"
import { useSession } from "@/lib/session"
import { useWorkVisible } from "@/lib/work"
import { IssueStatusIcon } from "@/components/issue-icons"
import { useIssueList, useIssueProjects } from "@/lib/issues"
import { useTheme } from "@/lib/theme"
import { cn } from "@/lib/utils"

function Item({ className, ...props }: React.ComponentProps<typeof CommandPrimitive.Item>) {
  return (
    <CommandPrimitive.Item
      className={cn(
        "flex h-9 cursor-default items-center gap-2.5 rounded-md px-2.5 text-sm outline-none select-none data-[selected=true]:bg-accent data-[selected=true]:text-accent-foreground [&_svg:not([class*='size-'])]:size-4 [&>svg]:shrink-0 [&>svg.lucide]:text-muted-foreground",
        className,
      )}
      {...props}
    />
  )
}

function Group({ className, ...props }: React.ComponentProps<typeof CommandPrimitive.Group>) {
  return (
    <CommandPrimitive.Group
      className={cn("px-1.5 py-1 **:[[cmdk-group-heading]]:px-2.5 **:[[cmdk-group-heading]]:pt-1.5 **:[[cmdk-group-heading]]:pb-1 **:[[cmdk-group-heading]]:text-2xs **:[[cmdk-group-heading]]:font-medium **:[[cmdk-group-heading]]:text-muted-foreground", className)}
      {...props}
    />
  )
}

function Keys({ keys }: { keys: string[] }) {
  return (
    <span className="ml-auto flex gap-1">
      {keys.map((k) => (
        <Kbd key={k}>{k}</Kbd>
      ))}
    </span>
  )
}

function jobValue(j: Job) {
  return [j.title ?? "", j.id, j.project, j.scope, j.state, ...Object.entries(j.labels ?? {}).map(([k, v]) => `${k}=${v} ${v}`)].join(" ")
}

export function CommandPalette({ open, onOpenChange }: { open: boolean; onOpenChange: (o: boolean) => void }) {
  const navigate = useNavigate()
  const { requestCancel, newIssue } = useAppActions()
  const { setTheme } = useTheme()
  const { copy } = useCopy()
  const jobs = useQuery({ ...q.jobs({ limit: 200 }), enabled: open })
  const { canCancel, can } = useSession()
  const workVisible = useWorkVisible()
  const [search, setSearch] = React.useState("")
  const issuesVisible = (useIssueProjects()?.length ?? 0) > 0
  // Issues are searched on the server (issues.list q=, every status), once typing pauses.
  const [words, setWords] = React.useState("")
  React.useEffect(() => {
    const t = window.setTimeout(() => setWords(search.trim()), 200)
    return () => window.clearTimeout(t)
  }, [search])
  const issues = useIssueList({ q: words, status: "all" }, open && issuesVisible && !!words)
  const issueHits = words && search.trim() ? issues.issues.slice(0, 8) : []

  React.useEffect(() => {
    if (!open) setSearch("")
  }, [open])

  const run = (fn: () => void) => {
    onOpenChange(false)
    fn()
  }
  const go = (to: string) => run(() => navigate({ to }))
  const all = jobs.data ?? []
  const idLike = /^j[0-9a-v]{3,}$/.test(search.trim())
  // An id that is not among the loaded jobs (older, or filtered out) is looked up directly.
  const lookup = useQuery({ ...q.job(search.trim()), enabled: open && idLike && !all.some((j) => j.id === search.trim()) && search.trim().length === 17, retry: false })
  const exact = all.find((j) => j.id === search.trim()) ?? lookup.data
  const active = all.filter((j) => isActive(j.state)).slice(0, search ? 50 : 4)
  const recent = all.filter((j) => !isActive(j.state)).slice(0, search ? 50 : 3)
  const cancellable = search ? all.filter((j) => isActive(j.state) && canCancel(j)) : []

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent showCloseButton={false} className="top-[14vh] translate-y-0 gap-0 overflow-hidden rounded-xl p-0 shadow-2xl shadow-black/20 sm:max-w-[600px]">
        <DialogTitle className="sr-only">Command palette</DialogTitle>
        <DialogDescription className="sr-only">Go to a job by id, navigate, or run an action.</DialogDescription>
        <CommandPrimitive loop className="flex flex-col" shouldFilter>
          <div className="flex items-center gap-2 border-b px-4">
            <CommandPrimitive.Input
              value={search}
              onValueChange={setSearch}
              autoFocus
              placeholder="Type a command, or a job id…"
              className="h-12 flex-1 bg-transparent text-base outline-none placeholder:text-muted-foreground"
            />
            <Kbd>esc</Kbd>
          </div>
          <CommandPrimitive.List className="max-h-[min(420px,60vh)] scroll-py-2 overflow-y-auto py-1.5">
            <CommandPrimitive.Empty className="py-10 text-center text-sm text-muted-foreground">
              {idLike ? "No job with that id." : "No results."}
            </CommandPrimitive.Empty>
            {exact && (
              <Group heading="Job">
                <Item value={`open ${exact.id}`} onSelect={() => go(`/jobs/${exact.id}`)}>
                  <ArrowRightIcon />
                  Go to job <span className="font-mono text-xs">{exact.id}</span>
                </Item>
              </Group>
            )}
            {active.length > 0 && (
              <Group heading="Active jobs">
                {active.map((j) => (
                  <JobItem key={j.id} job={j} onSelect={() => go(`/jobs/${j.id}`)} />
                ))}
              </Group>
            )}
            {issueHits.length > 0 && (
              <Group heading="Issues">
                {issueHits.map((i) => (
                  <Item key={i.key} value={`issue ${i.key} ${i.title} ${(i.labels ?? []).join(" ")}`} onSelect={() => run(() => navigate({ to: "/issues/$key", params: { key: i.key } }))}>
                    <IssueStatusIcon status={i.status} />
                    <span className="min-w-0 truncate font-medium">{i.title}</span>
                    <span className="ml-auto shrink-0 font-mono text-2xs text-muted-foreground">{i.key}</span>
                  </Item>
                ))}
              </Group>
            )}
            {recent.length > 0 && (
              <Group heading="Recent jobs">
                {recent.map((j) => (
                  <JobItem key={j.id} job={j} onSelect={() => go(`/jobs/${j.id}`)} />
                ))}
              </Group>
            )}
            <Group heading="Navigate">
              <Item onSelect={() => go("/")} value="Go to queue">
                <ListIcon /> Go to Queue <Keys keys={["G", "Q"]} />
              </Item>
              <Item onSelect={() => go("/approvals")} value="Go to approvals screenshots review approve">
                <CircleCheckBigIcon /> Go to Approvals <Keys keys={["G", "O"]} />
              </Item>
              {workVisible && (
                <Item onSelect={() => go("/work")} value="Go to work pull requests branches release">
                  <GitPullRequestIcon /> Go to Work <Keys keys={["G", "W"]} />
                </Item>
              )}
              {issuesVisible && (
                <Item onSelect={() => go("/issues")} value="Go to issues tracker bugs board">
                  <CircleDotIcon /> Go to Issues <Keys keys={["G", "I"]} />
                </Item>
              )}
              <Item onSelect={() => go("/agents")} value="Go to agents sessions">
                <BotIcon /> Go to Agents <Keys keys={["G", "A"]} />
              </Item>
              <Item onSelect={() => go("/machines")} value="Go to machines">
                <ServerIcon /> Go to Machines <Keys keys={["G", "M"]} />
              </Item>
              <Item onSelect={() => go("/projects")} value="Go to projects">
                <FolderGit2Icon /> Go to Projects <Keys keys={["G", "P"]} />
              </Item>
              <Item onSelect={() => go("/images")} value="Go to images built project images">
                <BoxIcon /> Go to Images
              </Item>
              <Item onSelect={() => go("/profiles")} value="Go to profiles learned costs">
                <GaugeIcon /> Go to Profiles
              </Item>
              <Item onSelect={() => go("/events")} value="Go to events">
                <ActivityIcon /> Go to Events <Keys keys={["G", "E"]} />
              </Item>
              <Item onSelect={() => go("/settings")} value="Go to settings">
                <SettingsIcon /> Go to Settings <Keys keys={["G", "S"]} />
              </Item>
              {can("admin") && (
                <Item onSelect={() => go("/tokens")} value="Go to tokens">
                  <KeyRoundIcon /> Go to Tokens
                </Item>
              )}
            </Group>
            <Group heading="Actions">
              {newIssue && (
                <Item onSelect={() => run(() => newIssue())} value="New issue create file bug report" data-palette-new-issue>
                  <PlusIcon /> New issue…
                </Item>
              )}
              {can("admin") && (
                <Item onSelect={() => run(() => navigate({ to: "/machines", search: { add: true } }))} value="Add machine invite join">
                  <PlusIcon /> Add a machine…
                </Item>
              )}
              {cancellable.map((j) => (
                <Item key={`cancel-${j.id}`} value={`cancel ${jobValue(j)}`} onSelect={() => run(() => requestCancel(j))}>
                  <BanIcon /> <span className="truncate">Cancel {jobLabel(j)}</span>
                  <span className="ml-auto font-mono text-2xs text-muted-foreground">{j.id}</span>
                </Item>
              ))}
              <Item onSelect={() => run(() => copy(window.location.origin, "Server URL copied"))} value="Copy server URL">
                <CopyIcon /> Copy server URL
              </Item>
              <Item onSelect={() => run(() => setTheme("dark"))} value="Theme dark">
                <MoonIcon /> Switch to dark theme
              </Item>
              <Item onSelect={() => run(() => setTheme("light"))} value="Theme light">
                <SunIcon /> Switch to light theme
              </Item>
              <Item onSelect={() => run(() => setTheme("system"))} value="Theme system">
                <MonitorIcon /> Use system theme
              </Item>
            </Group>
          </CommandPrimitive.List>
          <div className="flex h-9 items-center gap-4 border-t px-4 text-2xs text-muted-foreground">
            <span className="flex items-center gap-1.5">
              <Kbd>↑</Kbd>
              <Kbd>↓</Kbd> navigate
            </span>
            <span className="flex items-center gap-1.5">
              <Kbd>↵</Kbd> open
            </span>
            <span className="ml-auto hidden sm:inline">Search by title, id, project or label (pr=412)</span>
          </div>
        </CommandPrimitive>
      </DialogContent>
    </Dialog>
  )
}

function JobItem({ job: j, onSelect }: { job: Job; onSelect: () => void }) {
  const pr = j.labels?.pr
  const branch = j.labels?.branch
  return (
    <Item value={jobValue(j)} onSelect={onSelect}>
      <StatusIcon state={j.state} />
      {j.title ? (
        <>
          <span className="min-w-0 truncate font-medium">{j.title}</span>
          <span className="shrink-0 text-xs text-muted-foreground">
            {j.project}/{j.scope}
          </span>
        </>
      ) : (
        <>
          <span className="shrink-0 truncate">
            <span className="font-medium">{j.project}</span>
            <span className="text-muted-foreground">/</span>
            {j.scope}
          </span>
          <span className="min-w-0 truncate text-xs text-muted-foreground">{pr ? `#${pr} · ${branch}` : branch ?? j.labels?.requester}</span>
        </>
      )}
      <span className="ml-auto shrink-0 font-mono text-2xs text-muted-foreground">{j.id.slice(0, 8)}</span>
    </Item>
  )
}
