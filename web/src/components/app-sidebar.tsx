import { Link, useNavigate, useRouterState } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import {
  ActivityIcon,
  BarChart3Icon,
  CoinsIcon,
  BotIcon,
  CheckIcon,
  CircleCheckBigIcon,
  CircleDotIcon,
  ChevronsUpDownIcon,
  CopyIcon,
  BoxIcon,
  FolderGit2Icon,
  GaugeIcon,
  GitPullRequestIcon,
  KeyRoundIcon,
  ListIcon,
  LogOutIcon,
  ServerIcon,
  SettingsIcon,
} from "lucide-react"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuBadge,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarRail,
} from "@/components/ui/sidebar"
import { Avatar, useCopy } from "@/components/bits"
import { q } from "@/lib/api/queries"
import { PERSON_SCOPES } from "@/lib/api/types"
import type { LiveState } from "@/lib/live"
import { useSession } from "@/lib/session"
import { useWorkVisible } from "@/lib/work"
import { countText, useIssueList, useIssueProjects } from "@/lib/issues"
import { cn } from "@/lib/utils"

export function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 32 32" className={className} aria-hidden>
      <rect width="32" height="32" rx="7" className="fill-foreground" />
      <path d="M10.5 23V9.5h6.25a4.25 4.25 0 0 1 0 8.5H13.5" fill="none" className="stroke-background" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" />
      <circle cx="21.75" cy="22.25" r="2.1" className="fill-brand" />
    </svg>
  )
}

function strongestScope(scopes: readonly string[] | null) {
  for (const s of [...PERSON_SCOPES].reverse()) if (scopes?.includes(s)) return s
  return scopes?.[0] ?? ""
}

function ServerSwitcher({ live }: { live: LiveState }) {
  const { copy } = useCopy()
  const host = window.location.host
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <SidebarMenuButton size="lg" className="h-11 gap-2.5 px-2 data-[state=open]:bg-sidebar-accent">
          <Logo className="size-6 shrink-0" />
          <span className="grid min-w-0 flex-1 text-left leading-tight">
            <span className="truncate text-sm font-semibold text-sidebar-accent-foreground">Pitlane</span>
            <span className="flex items-center gap-1.5 truncate text-2xs text-muted-foreground">
              <span className={cn("size-1.5 shrink-0 rounded-full", live === "live" ? "bg-st-passed" : live === "offline" ? "bg-st-lost" : "bg-st-neutral")} />
              <span className="truncate">{host}</span>
            </span>
          </span>
          <ChevronsUpDownIcon className="ml-auto size-3.5! text-muted-foreground" />
        </SidebarMenuButton>
      </DropdownMenuTrigger>
      <DropdownMenuContent className="w-60" align="start" sideOffset={6}>
        <DropdownMenuLabel className="text-2xs font-medium text-muted-foreground">Server</DropdownMenuLabel>
        <DropdownMenuItem>
          <Logo className="size-4" />
          <span className="truncate">{host}</span>
          <CheckIcon className="ml-auto" />
        </DropdownMenuItem>
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => copy(window.location.origin, "Server URL copied")}>
          <CopyIcon />
          Copy server URL
        </DropdownMenuItem>
        <DropdownMenuItem disabled>
          <span className="text-2xs text-muted-foreground">Live updates: {live === "live" ? "connected" : live === "offline" ? "offline, reconnecting" : "connecting"}</span>
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function NavItem({ to, icon: Icon, label, hint, badge }: { to: string; icon: typeof ListIcon; label: string; hint?: string; badge?: React.ReactNode }) {
  const path = useRouterState({ select: (s) => s.location.pathname })
  const active = to === "/" ? path === "/" || path.startsWith("/jobs/") : path.startsWith(to)
  return (
    <SidebarMenuItem>
      <SidebarMenuButton asChild isActive={active} tooltip={hint ? `${label}  ${hint}` : label} className="h-7 gap-2.5 px-2 text-sm data-active:font-medium">
        <Link to={to}>
          <Icon className="size-4! text-muted-foreground group-data-[active=true]/menu-button:text-sidebar-accent-foreground" />
          <span>{label}</span>
        </Link>
      </SidebarMenuButton>
      {badge !== undefined && <SidebarMenuBadge className="h-7 peer-data-[size=default]/menu-button:top-0 text-2xs font-normal text-muted-foreground tabular">{badge}</SidebarMenuBadge>}
    </SidebarMenuItem>
  )
}

/** The count of approvals waiting for a decision: the one sidebar badge that asks for action. */
function PendingBadge({ n }: { n: number }) {
  return (
    <span className="inline-flex h-4 min-w-4 items-center justify-center rounded-full bg-st-lost/15 px-1 font-medium text-foreground" data-pending-approvals={n}>
      {n}
    </span>
  )
}

export function AppSidebar({ live }: { live: LiveState }) {
  const { session, can, logout } = useSession()
  const workVisible = useWorkVisible()
  const navigate = useNavigate()
  const stats = useQuery(q.stats())
  const machines = useQuery(q.machines())
  const agents = useQuery(q.agents())
  const approvals = useQuery(q.approvals())
  const issuesVisible = (useIssueProjects()?.length ?? 0) > 0
  const openIssues = useIssueList({}, issuesVisible)
  const agentsActive = agents.data?.filter((a) => a.running + a.queued > 0).length
  const counts = stats.data?.counts ?? {}
  const active = (counts.queued ?? 0) + (counts.running ?? 0)
  const online = machines.data?.filter((m) => m.online).length
  const scope = strongestScope(session.scopes)
  return (
    <Sidebar variant="inset" collapsible="icon">
      <SidebarHeader className="px-2 pt-2 pb-1">
        <SidebarMenu>
          <SidebarMenuItem>
            <ServerSwitcher live={live} />
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarHeader>
      <SidebarContent className="gap-0">
        <SidebarGroup className="py-1">
          <SidebarGroupContent>
            <SidebarMenu className="gap-px">
              <NavItem to="/" icon={ListIcon} label="Queue" hint="G Q" badge={active || undefined} />
              <NavItem to="/approvals" icon={CircleCheckBigIcon} label="Approvals" hint="G O" badge={approvals.data?.length ? <PendingBadge n={approvals.data.length} /> : undefined} />
              {workVisible && <NavItem to="/work" icon={GitPullRequestIcon} label="Work" hint="G W" />}
              {issuesVisible && <NavItem to="/issues" icon={CircleDotIcon} label="Issues" hint="G I" badge={openIssues.issues.length ? countText(openIssues.issues.length, openIssues.more) : undefined} />}
              <NavItem to="/agents" icon={BotIcon} label="Agents" hint="G A" badge={agentsActive || undefined} />
              <NavItem to="/machines" icon={ServerIcon} label="Machines" hint="G M" badge={machines.data ? `${online}/${machines.data.length}` : undefined} />
              <NavItem to="/projects" icon={FolderGit2Icon} label="Projects" hint="G P" />
              <NavItem to="/images" icon={BoxIcon} label="Images" />
              <NavItem to="/profiles" icon={GaugeIcon} label="Profiles" />
              <NavItem to="/events" icon={ActivityIcon} label="Events" hint="G E" />
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
        <SidebarGroup className="py-1">
          <SidebarGroupLabel className="h-7 px-2 text-2xs">Admin</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu className="gap-px">
              <NavItem to="/settings" icon={SettingsIcon} label="Settings" hint="G S" />
              {can("admin") && <NavItem to="/tokens" icon={KeyRoundIcon} label="Tokens" hint="G T" />}
              {can("admin") && <NavItem to="/usage" icon={BarChart3Icon} label="Usage" hint="G U" />}
              {can("admin") && <NavItem to="/savings" icon={CoinsIcon} label="Savings" />}
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
      </SidebarContent>
      <SidebarFooter className="p-2">
        <SidebarMenu>
          <SidebarMenuItem>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <SidebarMenuButton className="h-8 gap-2 px-2">
                  <Avatar name={session.user} className="size-5" />
                  <span className="truncate text-sm">{session.user}</span>
                  <span className="ml-auto rounded-[4px] border border-sidebar-border px-1 text-2xs text-muted-foreground">{scope}</span>
                </SidebarMenuButton>
              </DropdownMenuTrigger>
              <DropdownMenuContent className="w-56" side="top" align="start">
                <DropdownMenuLabel className="font-normal">
                  <div className="truncate text-sm font-medium" data-user>{session.user}</div>
                  {session.via ? (
                    <div className="text-2xs text-muted-foreground" data-via>
                      signed in via {session.via} · scope {(session.scopes ?? []).join(", ")}
                    </div>
                  ) : (
                    <div className="text-2xs text-muted-foreground">Token scope: {(session.scopes ?? []).join(", ")}</div>
                  )}
                  {!can("submit") && <div className="mt-1 text-2xs text-muted-foreground">Read only: this login can view everything and change nothing.</div>}
                </DropdownMenuLabel>
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  onSelect={() => {
                    void logout().then(() => navigate({ to: "/login" }))
                  }}
                >
                  <LogOutIcon />
                  {session.via ? `Log out of ${session.via}` : "Log out"}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarFooter>
      <SidebarRail />
    </Sidebar>
  )
}
