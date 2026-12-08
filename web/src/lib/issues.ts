import * as React from "react"
import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient, type InfiniteData, type QueryClient, type QueryKey } from "@tanstack/react-query"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { ISSUE_PAGE, q } from "@/lib/api/queries"
import { scopeAllows, type Assignee, type Issue, type IssueFilter, type IssueLink, type IssuePage, type IssuePriority, type IssueStatus, type IssueUpdate, type Project } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { useSession } from "@/lib/session"

/** Whether a login with these scopes may read the project's issues: the server's rule
 * (issues.expose, default submit). Writing needs submit as well. */
export const canSeeIssues = (p: Project, scopes: readonly string[] | null | undefined) => scopeAllows(scopes, p.spec.issues?.expose || "submit")

/** A project's issue key: issues.key, else derived from its name as the server does
 * (api.DeriveIssueKey: letters and digits upper-cased, leading digits dropped, at most 10). */
export function issueKeyOf(p: Project): string {
  if (p.spec.issues?.key) return p.spec.issues.key
  const k = p.name.toUpperCase().replace(/[^A-Z0-9]/g, "").replace(/^[0-9]+/, "").slice(0, 10)
  return /^[A-Z][A-Z0-9]{1,9}$/.test(k) ? k : ""
}

/** The projects whose issues this login may read (the sidebar, palette, `g i`, the New issue
 * dialog). undefined while the projects load. */
export function useIssueProjects(): Project[] | undefined {
  const { session } = useSession()
  const ps = useQuery({ ...q.projects(), select: (ps) => ps.filter((p) => canSeeIssues(p, session.scopes)) })
  return ps.data
}

export const STATUS_LABEL: Record<IssueStatus, string> = {
  backlog: "Backlog",
  todo: "Todo",
  in_progress: "In progress",
  in_review: "In review",
  done: "Done",
  cancelled: "Cancelled",
}
export const statusLabel = (s: string) => STATUS_LABEL[s as IssueStatus] ?? s

export const PRIORITY_LABEL: Record<IssuePriority, string> = {
  urgent: "Urgent",
  high: "High",
  medium: "Medium",
  low: "Low",
  none: "No priority",
}
export const priorityLabel = (p: string) => PRIORITY_LABEL[p as IssuePriority] ?? p

/**
 * issues.list as one list: the pages read so far, in the server's order (by status, priority,
 * then most recently updated), and more on loadMore. While new filters load, the previous
 * issues stay (placeholder) instead of a blank list.
 */
export function useIssueList(f: IssueFilter, enabled = true) {
  const r = useInfiniteQuery({ ...q.issues(f), enabled, placeholderData: keepPreviousData })
  const issues = React.useMemo(() => {
    const seen = new Set<string>()
    // A page boundary can move under a change; an issue read twice is shown once.
    return (r.data?.pages ?? [])
      .flatMap((p) => p.issues)
      .filter((i) => {
        if (seen.has(i.key)) return false
        seen.add(i.key)
        return true
      })
  }, [r.data])
  return {
    issues,
    /** Not every issue is read yet: counts are lower bounds. */
    more: !!r.hasNextPage,
    loadMore: () => void r.fetchNextPage(),
    loadingMore: r.isFetchingNextPage,
    isPending: r.isPending,
    error: r.error,
  }
}

/** A count of issues that may not all be read yet: "100+". */
export const countText = (n: number, more: boolean) => `${n}${more ? "+" : ""}`

/** The value the Assignee filter and the issues.update assignee take for an assignee: a person's
 * name, or agent:<agent> for an agent session. */
export const assigneeValue = (a?: Assignee | null) => (!a ? "none" : a.kind === "agent" ? `agent:${a.agent || a.session || ""}` : a.name ?? "")

/** How an assignee is shown: a person's name, an agent's name (and its session's title). */
export const assigneeName = (a: Assignee) => (a.kind === "agent" ? a.agent || a.session || "agent" : a.name || "")

/** The issue's latest link of a kind (links come oldest first). */
export function latestLink(i: Issue, kind: IssueLink["kind"]): IssueLink | undefined {
  const ls = (i.links ?? []).filter((l) => l.kind === kind)
  return ls[ls.length - 1]
}

/** The number of a pull request ref, pr:<number>. */
export const prNumber = (ref: string) => Number(ref.replace(/^pr:/, "")) || undefined

/** What a patch changes as the lists show it, applied before the server answers. The revision
 * goes up by one when anything changes, as the server's does: an edit started right after this
 * one names the revision the server will be at. */
function applyPatch(i: Issue, p: IssueUpdate, me: string): Issue {
  const next = { ...i }
  if (p.title !== undefined) next.title = p.title
  if (p.body !== undefined) next.body = p.body
  if (p.status !== undefined) next.status = p.status as IssueStatus
  if (p.priority !== undefined) next.priority = p.priority as IssuePriority
  if (p.add_labels || p.remove_labels) {
    const drop = new Set((p.remove_labels ?? []).map((l) => l.toLowerCase()))
    const labels = (i.labels ?? []).filter((l) => !drop.has(l.toLowerCase()))
    for (const l of p.add_labels ?? []) if (!labels.some((x) => x.toLowerCase() === l.toLowerCase())) labels.push(l)
    next.labels = labels
  }
  if (p.assignee !== undefined) next.assignee = p.assignee === "none" ? null : { kind: "person", name: p.assignee === "me" ? me : p.assignee }
  const changed =
    next.title !== i.title ||
    (next.body ?? "") !== (i.body ?? "") ||
    next.status !== i.status ||
    next.priority !== i.priority ||
    JSON.stringify(next.labels ?? []) !== JSON.stringify(i.labels ?? []) ||
    JSON.stringify(next.assignee ?? null) !== JSON.stringify(i.assignee ?? null)
  if (changed) next.revision = i.revision + 1
  return next
}

/** The fields issues.update answers with, over what a cache holds (lists hold no body or
 * activity; the issue page keeps its activity until it is read again). */
function withFields(i: Issue, r: Issue): Issue {
  return {
    ...i,
    title: r.title,
    status: r.status,
    priority: r.priority,
    labels: r.labels,
    assignee: r.assignee,
    revision: r.revision,
    updated_at: r.updated_at,
    closed_at: r.closed_at,
    ...(i.body !== undefined ? { body: r.body } : {}),
  }
}

/** Puts an issue as it now is into every cache that holds it. */
function putIssue(qc: QueryClient, r: Issue) {
  const one = (i: Issue) => (i.key === r.key ? withFields(i, r) : i)
  qc.setQueriesData<InfiniteData<IssuePage>>({ queryKey: ["issues", "list"] }, (old) => old && { ...old, pages: old.pages.map((p) => ({ ...p, issues: p.issues.map(one) })) })
  qc.setQueryData<Issue>(q.issue(r.key).queryKey, (old) => old && one(old))
}

/**
 * issues.update, shown at once: the lists and the issue change before the server answers, and go
 * back as they were when it refuses (a toast says why). The server's answer then goes into the
 * caches, and the lists are refreshed for this issue only (refreshIssues).
 */
export function useIssueUpdate() {
  const qc = useQueryClient()
  const { session } = useSession()
  return useMutation({
    mutationFn: ({ issue, patch }: { issue: Issue; patch: IssueUpdate }) => api.issuesUpdate(issue.key, patch),
    onMutate: async ({ issue, patch }) => {
      await qc.cancelQueries({ queryKey: ["issues"] })
      const snapshot: [QueryKey, unknown][] = qc.getQueriesData({ queryKey: ["issues"] })
      const one = (i: Issue) => (i.key === issue.key ? applyPatch(i, patch, session.user) : i)
      qc.setQueriesData<InfiniteData<IssuePage>>({ queryKey: ["issues", "list"] }, (old) => old && { ...old, pages: old.pages.map((p) => ({ ...p, issues: p.issues.map(one) })) })
      qc.setQueryData<Issue>(q.issue(issue.key).queryKey, (old) => old && one(old))
      return { snapshot }
    },
    onSuccess: (r) => putIssue(qc, r),
    onError: (e, { issue }, ctx) => {
      for (const [k, d] of ctx?.snapshot ?? []) qc.setQueryData(k, d)
      toastError(e, e instanceof ApiError && e.code === "conflict" ? `${issue.key} changed since you opened it` : `Could not update ${issue.key}`)
    },
    onSettled: (_r, _e, { issue }) => refreshIssues(qc, [issue.key]),
  })
}

/** The filter a list query was made for (its key's third element). */
function filterOf(key: QueryKey): IssueFilter {
  const f = (key[2] ?? {}) as Record<string, string>
  const v = (k: string) => f[k] || undefined
  return { project: v("project"), status: v("status"), priority: v("priority"), label: v("label"), assignee: v("assignee"), q: v("q") }
}

const STATUS_SETS: Record<string, string[]> = { open: ["backlog", "todo", "in_progress", "in_review"], closed: ["done", "cancelled"] }
const inStatus = (status: string | undefined, s: string) => !status || status === "all" || (STATUS_SETS[status] ?? status.split(",")).includes(s)

/**
 * After issues changed (an event, or a change made here): each issue read once, its page in the
 * issue view refreshed, and each list read again from its first page only, not every page it
 * has loaded. A list with more pages keeps them, with the changed issues patched in place;
 * issues the new first page no longer holds (pushed down by one that now comes first) move to
 * the start of the second page instead of going missing. Inactive lists are only marked stale.
 */
export async function refreshIssues(qc: QueryClient, keys: string[]) {
  const wanted = [...new Set(keys.map((k) => k.toUpperCase()))]
  for (const k of wanted) void qc.invalidateQueries({ queryKey: q.issue(k).queryKey })
  void qc.invalidateQueries({ queryKey: ["issues", "facets"] })
  let fresh: Map<string, Issue> | undefined
  const changedIssues = async () => {
    if (!fresh) {
      const read = await Promise.all(wanted.map((k) => api.issuesGet(k, { activityLimit: 1 }).catch(() => undefined)))
      fresh = new Map(read.filter((i): i is Issue => !!i).map((i) => [i.key, i]))
    }
    return fresh
  }
  for (const query of qc.getQueryCache().findAll({ queryKey: ["issues", "list"] })) {
    const data = query.state.data as InfiniteData<IssuePage, string> | undefined
    if (!data) continue
    if (!query.isActive()) {
      void qc.invalidateQueries({ queryKey: query.queryKey, exact: true, refetchType: "none" })
      continue
    }
    const f = filterOf(query.queryKey)
    let first: IssuePage
    try {
      first = await api.issuesList(f, { limit: ISSUE_PAGE })
    } catch {
      continue // the next change or a reload reads it again
    }
    if (data.pages.length <= 1) {
      qc.setQueryData<InfiniteData<IssuePage, string>>(query.queryKey, { pages: [first], pageParams: [""] })
      continue
    }
    const changed = await changedIssues()
    const onFirst = new Set(first.issues.map((i) => i.key))
    const patch = (i: Issue) => {
      const c = changed.get(i.key)
      return c ? withFields(i, c) : i
    }
    // Pushed off the first page: the unchanged ones, and changed ones still in the list's statuses.
    const pushed = data.pages[0]!.issues.filter((i) => !onFirst.has(i.key)).map(patch).filter((i) => !changed.has(i.key) || inStatus(f.status, i.status))
    const rest = data.pages.slice(1).map((p, n) => ({ ...p, issues: [...(n === 0 ? pushed : []), ...p.issues.filter((i) => !onFirst.has(i.key)).map(patch)] }))
    qc.setQueryData<InfiniteData<IssuePage, string>>(query.queryKey, { pages: [first, ...rest], pageParams: data.pageParams })
  }
}
