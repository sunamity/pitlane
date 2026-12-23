import { createRootRoute, createRoute, createRouter, Outlet } from "@tanstack/react-router"
import { Shell } from "@/components/shell"
import { AgentsPage } from "@/routes/agents"
import { ApprovalsPage, type ApprovalsSearch } from "@/routes/approvals"
import { EventsPage } from "@/routes/events"
import { IssuePage } from "@/routes/issue"
import { IssuesPage, type IssuesSearch } from "@/routes/issues"
import { GroupPage } from "@/routes/group"
import { JobPage } from "@/routes/job"
import { LoginPage } from "@/routes/login"
import { MachinesPage } from "@/routes/machines"
import { NotFound } from "@/routes/not-found"
import { ProjectPage, type ProjectSearch } from "@/routes/project"
import { ProfilesPage } from "@/routes/profiles"
import { ImagesPage } from "@/routes/images"
import { ProjectsPage } from "@/routes/projects"
import { QueuePage, type QueueSearch } from "@/routes/queue"
import { SettingsPage } from "@/routes/settings"
import { TokensPage } from "@/routes/tokens"
import { UsagePage } from "@/routes/usage"
import { SavingsPage } from "@/routes/savings"
import { WorkPage, type WorkSearch } from "@/routes/work"

const str = (v: unknown) => (typeof v === "string" && v ? v : undefined)

const root = createRootRoute({ component: Outlet, notFoundComponent: NotFound })

const login = createRoute({
  getParentRoute: () => root,
  path: "/login",
  component: LoginPage,
  validateSearch: (s: Record<string, unknown>): { next?: string } => ({ next: str(s.next) }),
})

// Everything else needs a session and lives in the app shell.
const app = createRoute({ getParentRoute: () => root, id: "app", component: Shell })

const queue = createRoute({
  getParentRoute: () => app,
  path: "/",
  component: QueuePage,
  validateSearch: (s: Record<string, unknown>): QueueSearch => ({ state: str(s.state), project: str(s.project), label: str(s.label), q: str(s.q), group: str(s.group) }),
})
const work = createRoute({
  getParentRoute: () => app,
  path: "/work",
  component: WorkPage,
  validateSearch: (s: Record<string, unknown>): WorkSearch => ({ project: str(s.project), stage: str(s.stage), who: str(s.who), q: str(s.q) }),
})
const approvals = createRoute({
  getParentRoute: () => app,
  path: "/approvals",
  component: ApprovalsPage,
  validateSearch: (s: Record<string, unknown>): ApprovalsSearch => ({ tab: s.tab === "decided" || s.tab === "all" ? s.tab : undefined, project: str(s.project) }),
})
const issues = createRoute({
  getParentRoute: () => app,
  path: "/issues",
  component: IssuesPage,
  validateSearch: (s: Record<string, unknown>): IssuesSearch => ({
    view: s.view === "board" ? "board" : undefined,
    project: str(s.project),
    status: str(s.status),
    priority: str(s.priority),
    label: str(s.label),
    assignee: str(s.assignee),
    q: str(s.q),
    deps: s.deps === "blocked" || s.deps === "ready" ? s.deps : undefined,
  }),
})
const issue = createRoute({ getParentRoute: () => app, path: "/issues/$key", component: IssuePage })
const job = createRoute({ getParentRoute: () => app, path: "/jobs/$id", component: JobPage })
const group = createRoute({ getParentRoute: () => app, path: "/groups/$id", component: GroupPage })
const machines = createRoute({
  getParentRoute: () => app,
  path: "/machines",
  component: MachinesPage,
  validateSearch: (s: Record<string, unknown>): { add?: boolean } => ({ add: s.add === true || s.add === "true" ? true : undefined }),
})
const projects = createRoute({ getParentRoute: () => app, path: "/projects", component: ProjectsPage })
const project = createRoute({
  getParentRoute: () => app,
  path: "/projects/$name",
  component: ProjectPage,
  validateSearch: (s: Record<string, unknown>): ProjectSearch => ({ tab: str(s.tab) as ProjectSearch["tab"], from: Number(s.from) || undefined }),
})
const events = createRoute({
  getParentRoute: () => app,
  path: "/events",
  component: EventsPage,
  validateSearch: (s: Record<string, unknown>): { type?: string } => ({ type: str(s.type) }),
})
const agents = createRoute({
  getParentRoute: () => app,
  path: "/agents",
  component: AgentsPage,
  validateSearch: (s: Record<string, unknown>): { hours?: number } => ({ hours: Number(s.hours) || undefined }),
})
const profiles = createRoute({
  getParentRoute: () => app,
  path: "/profiles",
  component: ProfilesPage,
  validateSearch: (s: Record<string, unknown>): { project?: string } => ({ project: str(s.project) }),
})
const images = createRoute({
  getParentRoute: () => app,
  path: "/images",
  component: ImagesPage,
  validateSearch: (s: Record<string, unknown>): { project?: string } => ({ project: str(s.project) }),
})
const settings = createRoute({ getParentRoute: () => app, path: "/settings", component: SettingsPage })
const tokens = createRoute({ getParentRoute: () => app, path: "/tokens", component: TokensPage })
const usage = createRoute({ getParentRoute: () => app, path: "/usage", component: UsagePage })
const savings = createRoute({ getParentRoute: () => app, path: "/savings", component: SavingsPage })

const routeTree = root.addChildren([login, app.addChildren([queue, approvals, work, issues, issue, job, group, agents, machines, projects, project, images, profiles, events, settings, tokens, usage, savings])])

export const router = createRouter({ routeTree, defaultPreload: "intent", scrollRestoration: true })

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router
  }
}
