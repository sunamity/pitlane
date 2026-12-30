// One event stream per tab (GET /v1/events, authenticated by the session cookie). Events only
// invalidate TanStack Query caches; the pages re-read the API. Invalidations are batched.
import * as React from "react"
import { useQueryClient } from "@tanstack/react-query"
import * as api from "@/lib/api/client"
import { EVENT_TYPES, type PitlaneEvent } from "@/lib/api/types"
import { refreshIssues } from "@/lib/issues"

function keysFor(ev: PitlaneEvent): (readonly unknown[])[] {
  const t = String(ev.type)
  if (t.startsWith("job.")) {
    const keys: (readonly unknown[])[] = [["jobs"], ["stats"], ["events"]]
    if (ev.job_id) keys.push(["job", ev.job_id])
    if (typeof ev.data?.group === "string") keys.push(["group", ev.data.group])
    // Machines change when a job takes or frees room; agent sessions when a job comes or goes.
    if (["job.started", "job.finished", "job.requeued", "job.preempted"].includes(t)) keys.push(["machines"])
    // Agent sessions and work items change when a job comes, starts or ends.
    if (["job.queued", "job.started", "job.finished", "job.requeued", "job.preempted"].includes(t)) keys.push(["agents"], ["work"])
    if (t === "job.queued") keys.push(["approvals"]) // A branch may have a new head.
    if (t === "job.finished") keys.push(["profiles"])
    return keys
  }
  if (t.startsWith("machine.")) return [["machines"], ["events"], ["jobs"]]
  if (t.startsWith("cloud.")) return [["machines", "cloud"], ["events"]]
  if (t === "project.applied") return [["projects"], ["events"], ["work"], ["release"]]
  // A sync can ask for an approval (vcs.approval_label) or move a subject's head (stale).
  if (t === "work.updated") return [["work"], ["release"], ["events"], ["approvals"]]
  if (t.startsWith("approval.")) return [["approvals"], ["events"]]
  // An issue's attachment names its issue (refreshed by issueKeyOf below); others are approvals'.
  if (t.startsWith("attachment.")) return ev.data?.issue ? [["events"]] : [["approvals"], ["events"]]
  if (t.startsWith("issue.")) return [["events"]]
  if (t === "settings.changed") return [["settings"], ["events"], ["jobs"], ["profiles"]]
  if (t.startsWith("token.")) return [["tokens"], ["events"], ["session"]]
  if (t.startsWith("image.")) return ev.job_id ? [["images"], ["events"], ["job", ev.job_id]] : [["images"], ["events"]]
  return [["events"]]
}

/** The issue an event is about: issue.* events carry its key, an issue attachment's its issue. */
function issueKeyOf(ev: PitlaneEvent): string | undefined {
  const t = String(ev.type)
  const v = t.startsWith("issue.") ? ev.data?.key : t.startsWith("attachment.") ? ev.data?.issue : undefined
  return typeof v === "string" && v ? v : undefined
}

export type LiveState = "connecting" | "live" | "offline"

export function useLiveEvents(): LiveState {
  const qc = useQueryClient()
  const [state, setState] = React.useState<LiveState>("connecting")
  React.useEffect(() => {
    let es: EventSource | null = null
    let closed = false
    const pending = new Map<string, readonly unknown[]>()
    const issues = new Set<string>()
    // Keys being read again: an event for one waits until that read is done. On a busy server
    // events come faster than a list loads, and each would cancel the read before it.
    const reading = new Set<string>()
    let timer: number | undefined
    const schedule = () => {
      if (!closed) timer ??= window.setTimeout(flush, 250)
    }
    const flush = () => {
      timer = undefined
      for (const [id, key] of [...pending]) {
        if (reading.has(id)) continue
        pending.delete(id)
        reading.add(id)
        void qc.invalidateQueries({ queryKey: key }).finally(() => {
          reading.delete(id)
          if (pending.has(id)) schedule()
        })
      }
      // Issues: each changed one read once and the lists from their first page, not every page.
      if (issues.size) void refreshIssues(qc, [...issues])
      issues.clear()
    }
    const onEvent = (e: MessageEvent<string>) => {
      try {
        const ev = JSON.parse(e.data) as PitlaneEvent
        for (const k of keysFor(ev)) pending.set(JSON.stringify(k), k)
        const issue = issueKeyOf(ev)
        if (issue) issues.add(issue)
      } catch {
        return
      }
      schedule()
    }
    // Start after the newest event: the stream would otherwise replay the whole history.
    void api
      .eventsList({ newest: true, limit: 1 })
      .catch(() => [])
      .then((latest) => {
        if (closed) return
        const since = latest[0]?.seq ?? 0
        es = new EventSource(`/v1/events?since=${since}`, { withCredentials: true })
        es.onopen = () => setState("live")
        es.onerror = () => setState(es?.readyState === EventSource.CLOSED ? "offline" : "connecting")
        for (const t of EVENT_TYPES) es.addEventListener(t, onEvent as EventListener)
        es.onmessage = onEvent
      })
    return () => {
      closed = true
      es?.close()
      window.clearTimeout(timer)
    }
  }, [qc])
  return state
}
