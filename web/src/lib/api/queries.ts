import { queryOptions } from "@tanstack/react-query"
import * as api from "./client"
import type { JobFilter } from "./types"

// Query keys start with the resource, so the live event stream can invalidate by prefix.
export const q = {
  me: () => queryOptions({ queryKey: ["me"], queryFn: api.me, staleTime: 60_000 }),
  jobs: (f: JobFilter = {}) => queryOptions({ queryKey: ["jobs", f], queryFn: () => api.jobsList(f) }),
  job: (id: string) => queryOptions({ queryKey: ["job", id], queryFn: () => api.jobsGet(id) }),
  stats: (f: { project?: string; labels?: Record<string, string> } = {}) =>
    queryOptions({ queryKey: ["stats", f], queryFn: () => api.jobsStats(f) }),
  outputs: (id: string) => queryOptions({ queryKey: ["outputs", id], queryFn: () => api.outputsGet(id) }),
  machines: () => queryOptions({ queryKey: ["machines"], queryFn: api.machinesList }),
  // Under "machines", so every machine.* event (requested, approved, rejected, joined) refreshes it.
  machineRequests: () => queryOptions({ queryKey: ["machines", "requests"], queryFn: api.machinesRequests }),
  projects: () => queryOptions({ queryKey: ["projects"], queryFn: api.projectsList }),
  project: (name: string) => queryOptions({ queryKey: ["projects", name], queryFn: () => api.projectsGet(name) }),
  history: (name: string) => queryOptions({ queryKey: ["projects", name, "history"], queryFn: () => api.projectsHistory(name) }),
  work: (project?: string) => queryOptions({ queryKey: ["work", project ?? ""], queryFn: () => api.workList(project), meta: { showsForbidden: true } }),
  release: (project: string) => queryOptions({ queryKey: ["release", project], queryFn: () => api.releasesNext(project) }),
  agents: (hours = 24) => queryOptions({ queryKey: ["agents", hours], queryFn: () => api.agentsList(hours) }),
  profiles: (project?: string) => queryOptions({ queryKey: ["profiles", project], queryFn: () => api.profilesList(project) }),
  settings: () => queryOptions({ queryKey: ["settings"], queryFn: api.settingsGet }),
  tokens: () => queryOptions({ queryKey: ["tokens"], queryFn: api.tokensList }),
  events: (o: { types?: string[]; job?: string; limit?: number } = {}) =>
    queryOptions({ queryKey: ["events", o], queryFn: () => api.eventsList({ ...o, newest: true }) }),
  usage: (from: string) => queryOptions({ queryKey: ["usage", from], queryFn: () => api.usageReport(from) }),
}
