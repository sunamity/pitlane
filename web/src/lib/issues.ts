import * as React from "react"
import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient, type InfiniteData, type QueryClient, type QueryKey } from "@tanstack/react-query"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { ISSUE_PAGE, q } from "@/lib/api/queries"
import { OPEN_STATUSES, scopeAllows, type Assignee, type Issue, type IssueDep, type IssueFilter, type IssueLink, type IssuePage, type IssuePriority, type IssueStatus, type IssueUpdate, type Project } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { useSession } from "@/lib/session"
import { toast } from "sonner"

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
    blocked_by: r.blocked_by,
    blocks: r.blocks,
    blocked_by_open: r.blocked_by_open,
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
    onSuccess: (r, { patch }) => {
      putIssue(qc, r)
      // Moving a blocked issue on is allowed; it is said, never refused. From the server's answer,
      // so a move from the board or a reopen straight into progress warns too.
      const waits = openBlockers(r)
      if (waits.length > 0 && (patch.status === "in_progress" || patch.status === "in_review"))
        toast.warning(`${r.key} is still blocked`, { description: `It waits for ${waits.map((d) => d.key).join(", ")}.` })
    },
    onError: (e, { issue }, ctx) => {
      for (const [k, d] of ctx?.snapshot ?? []) qc.setQueryData(k, d)
      toastError(e, e instanceof ApiError && e.code === "conflict" ? `${issue.key} changed since you opened it` : `Could not update ${issue.key}`)
    },
    onSettled: (_r, _e, { issue }) => refreshIssues(qc, [issue.key]),
  })
}

/** The open blockers of an open issue (a closed one is never blocked). */
export function openBlockers(i: Issue): IssueDep[] {
  if (!OPEN_STATUSES.includes(i.status)) return []
  return (i.blocked_by ?? []).filter((d) => OPEN_STATUSES.includes(d.status))
}

/** "Blocked by 2 open issues": what the blocked sign says to a screen reader and in its tooltip. */
export const blockedText = (n: number) => `Blocked by ${n} open ${n === 1 ? "issue" : "issues"}`

/**
 * issues.block and issues.unblock: issue waits for blocker, or no longer. The answer (the blocked
 * issue) goes into the caches; both issues and the lists are read again, since the other side
 * changed too. A refusal (a loop, say) is a toast with the server's message.
 */
export function useIssueDeps() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ issue, blocker, remove }: { issue: string; blocker: string; remove?: boolean }) =>
      remove ? api.issuesUnblock(issue, blocker) : api.issuesBlock(issue, blocker),
    onSuccess: (r) => putIssue(qc, r),
    onError: (e, { issue, blocker, remove }) => toastError(e, remove ? `Could not remove ${blocker} from ${issue}` : `${issue} cannot wait for ${blocker}`),
    onSettled: (_r, _e, { issue, blocker }) => refreshIssues(qc, [issue, blocker]),
  })
}

/** The filter a list query was made for (its key's third element). */
function filterOf(key: QueryKey): IssueFilter {
  const f = (key[2] ?? {}) as Record<string, string>
  const v = (k: string) => f[k] || undefined
  return { project: v("project"), status: v("status"), priority: v("priority"), label: v("label"), assignee: v("assignee"), q: v("q"), deps: v("deps") }
}

// The latest refresh started per list (by query hash): an older one that finishes later is dropped.
const refreshing = new Map<string, number>()

/**
 * After issues changed (an event, or a change made here): each changed issue's page in the
 * issue view refreshed, and each list on screen read again whole: every page it had loaded, in
 * one go, following the cursors, then put in place at once. A list on no screen is only marked
 * stale. Correct over cheap: a change can move an issue between pages or out of a filter.
 */
export async function refreshIssues(qc: QueryClient, keys: string[]) {
  const changed = new Set(keys.map((k) => k.toUpperCase()))
  for (const k of changed) void qc.invalidateQueries({ queryKey: q.issue(k).queryKey })
  // An issue that waits for (or blocks) a changed one shows that one's status: read it again too,
  // so a blocker closed or reopened elsewhere updates the count on its dependent's open page.
  const refers = (i: Issue) => [...(i.blocked_by ?? []), ...(i.blocks ?? [])].some((d) => changed.has(d.key.toUpperCase()))
  void qc.invalidateQueries({ queryKey: ["issues", "one"], predicate: (query) => !!query.state.data && refers(query.state.data as Issue) })
  void qc.invalidateQueries({ queryKey: ["issues", "facets"] })
  await Promise.all(
    qc
      .getQueryCache()
      .findAll({ queryKey: ["issues", "list"] })
      .filter((query) => query.state.data !== undefined)
      .map((query) => {
        if (query.isActive()) return refreshList(qc, query.queryKey, query.queryHash)
        return qc.invalidateQueries({ queryKey: query.queryKey, exact: true, refetchType: "none" })
      }),
  )
}

/** Reads a list's loaded pages again and replaces them, unless something newer got there first:
 * a later refresh drops this one, and a change to the list meanwhile (a Load more) is read again. */
async function refreshList(qc: QueryClient, key: QueryKey, hash: string) {
  const mine = (refreshing.get(hash) ?? 0) + 1
  refreshing.set(hash, mine)
  for (let attempt = 0; attempt < 3; attempt++) {
    const start = qc.getQueryData<InfiniteData<IssuePage, string>>(key)
    if (!start) return
    const pages: IssuePage[] = []
    const pageParams: string[] = []
    let cursor = ""
    try {
      for (let n = 0; n < start.pages.length; n++) {
        const page = await api.issuesList(filterOf(key), { cursor: cursor || undefined, limit: ISSUE_PAGE })
        pages.push(page)
        pageParams.push(cursor)
        if (!page.next) break
        cursor = page.next
      }
    } catch {
      return // the next change or a reload reads it again
    }
    if (refreshing.get(hash) !== mine) return
    let applied = false
    qc.setQueryData<InfiniteData<IssuePage, string>>(key, (now) => {
      if (now !== start) return now // changed while this read: read again
      applied = true
      return { pages, pageParams }
    })
    if (applied) return
  }
}
