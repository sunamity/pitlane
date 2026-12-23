import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query"
import * as api from "./client"
import type { IssueFilter, JobFilter } from "./types"

/** Issues per page of issues.list (the server's default). */
export const ISSUE_PAGE = 100

// Query keys start with the resource, so the live event stream can invalidate by prefix.
export const q = {
  me: () => queryOptions({ queryKey: ["me"], queryFn: api.me, staleTime: 60_000 }),
  jobs: (f: JobFilter = {}) => queryOptions({ queryKey: ["jobs", f], queryFn: () => api.jobsList(f) }),
  job: (id: string) => queryOptions({ queryKey: ["job", id], queryFn: () => api.jobsGet(id) }),
  group: (id: string) => queryOptions({ queryKey: ["group", id], queryFn: () => api.groupsGet(id) }),
  stats: (f: { project?: string; labels?: Record<string, string> } = {}) =>
    queryOptions({ queryKey: ["stats", f], queryFn: () => api.jobsStats(f) }),
  outputs: (id: string) => queryOptions({ queryKey: ["outputs", id], queryFn: () => api.outputsGet(id) }),
  machines: () => queryOptions({ queryKey: ["machines"], queryFn: api.machinesList }),
  // Under "machines" too: a worker's join, jobs and removal are machine and job events.
  cloud: () => queryOptions({ queryKey: ["machines", "cloud"], queryFn: api.cloudStatus }),
  cloudConfig: () => queryOptions({ queryKey: ["machines", "cloud", "config"], queryFn: api.cloudConfigGet }),
  // Under "machines", so every machine.* event (requested, approved, rejected, joined) refreshes it.
  machineRequests: () => queryOptions({ queryKey: ["machines", "requests"], queryFn: api.machinesRequests }),
  projects: () => queryOptions({ queryKey: ["projects"], queryFn: api.projectsList }),
  project: (name: string) => queryOptions({ queryKey: ["projects", name], queryFn: () => api.projectsGet(name) }),
  history: (name: string) => queryOptions({ queryKey: ["projects", name, "history"], queryFn: () => api.projectsHistory(name) }),
  work: (project?: string) => queryOptions({ queryKey: ["work", project ?? ""], queryFn: () => api.workList(project), meta: { showsForbidden: true } }),
  // Under "approvals", so every approval.* and attachment.* event refreshes them.
  approvals: (state: "pending" | "decided" | "all" = "pending") => queryOptions({ queryKey: ["approvals", state], queryFn: () => api.approvalsList(state) }),
  approval: (project: string, subject: string) => queryOptions({ queryKey: ["approvals", "one", project, subject], queryFn: () => api.approvalsGet(project, subject) }),
  // Under "issues", so every issue.* and attachment.* event refreshes them. Pages of ISSUE_PAGE,
  // read on as the viewer asks for more; the unfiltered open issues are shared by the sidebar's
  // count, the palette and the pickers.
  issues: (f: IssueFilter = {}) =>
    infiniteQueryOptions({
      queryKey: ["issues", "list", { project: f.project ?? "", status: f.status ?? "open", priority: f.priority ?? "", label: f.label ?? "", assignee: f.assignee ?? "", q: f.q ?? "", deps: f.deps ?? "" }],
      queryFn: ({ pageParam }) => api.issuesList(f, { cursor: pageParam || undefined, limit: ISSUE_PAGE }),
      initialPageParam: "",
      getNextPageParam: (last) => last.next,
      meta: { showsForbidden: true },
    }),
  // What the Label and Assignee filters and the pickers offer: every open issue's, not a page's.
  issueFacets: (project?: string) => queryOptions({ queryKey: ["issues", "facets", project ?? ""], queryFn: () => api.issuesFacets(project), staleTime: 30_000 }),
  // An issue of a project the login may not read answers not_found, as a missing one does: the
  // page says which it is.
  issue: (key: string) => queryOptions({ queryKey: ["issues", "one", key.toUpperCase()], queryFn: () => api.issuesGet(key), meta: { showsForbidden: true, showsNotFound: true } }),
  release: (project: string) => queryOptions({ queryKey: ["release", project], queryFn: () => api.releasesNext(project) }),
  agents: (hours = 24) => queryOptions({ queryKey: ["agents", hours], queryFn: () => api.agentsList(hours) }),
  profiles: (project?: string) => queryOptions({ queryKey: ["profiles", project], queryFn: () => api.profilesList(project) }),
  // While a machine builds, nothing announces a build lease that ends without an upload: poll.
  images: (project?: string) =>
    queryOptions({
      queryKey: ["images", project],
      queryFn: () => api.imagesList(project),
      refetchInterval: (query) => (query.state.data?.some((i) => i.state === "building") ? 5_000 : false),
    }),
  settings: () => queryOptions({ queryKey: ["settings"], queryFn: api.settingsGet }),
  tokens: () => queryOptions({ queryKey: ["tokens"], queryFn: api.tokensList }),
  events: (o: { types?: string[]; job?: string; limit?: number } = {}) =>
    queryOptions({ queryKey: ["events", o], queryFn: () => api.eventsList({ ...o, newest: true }) }),
  usage: (from: string) => queryOptions({ queryKey: ["usage", from], queryFn: () => api.usageReport(from) }),
  savings: (from?: string) => queryOptions({ queryKey: ["savings", from ?? "all"], queryFn: () => api.savingsReport(from) }),
}
