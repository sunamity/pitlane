// One event stream per tab (GET /v1/events, authenticated by the session cookie). Events only
// invalidate TanStack Query caches; the pages re-read the API. Invalidations are batched.
import * as React from "react"
import { useQueryClient } from "@tanstack/react-query"
import * as api from "@/lib/api/client"
import { EVENT_TYPES, type PitlaneEvent } from "@/lib/api/types"

function keysFor(ev: PitlaneEvent): (readonly unknown[])[] {
  const t = String(ev.type)
  if (t.startsWith("job.")) {
    const keys: (readonly unknown[])[] = [["jobs"], ["stats"], ["events"]]
    if (ev.job_id) keys.push(["job", ev.job_id])
    // Machines change when a job takes or frees room; agent sessions when a job comes or goes.
    if (["job.started", "job.finished", "job.requeued", "job.preempted"].includes(t)) keys.push(["machines"])
    // Agent sessions and work items change when a job comes, starts or ends.
    if (["job.queued", "job.started", "job.finished", "job.requeued", "job.preempted"].includes(t)) keys.push(["agents"], ["work"])
    if (t === "job.finished") keys.push(["profiles"])
    return keys
  }
  if (t.startsWith("machine.")) return [["machines"], ["events"], ["jobs"]]
  if (t === "project.applied") return [["projects"], ["events"], ["work"], ["release"]]
  // A sync can ask for an approval (vcs.approval_label) or move a subject's head (stale).
  if (t === "work.updated") return [["work"], ["release"], ["events"], ["approvals"]]
  if (t.startsWith("approval.")) return [["approvals"], ["events"]]
  // An attachment belongs to an approval or an issue; the event says which only by its subject.
  if (t.startsWith("attachment.")) return [["approvals"], ["issues"], ["events"]]
  if (t.startsWith("issue.")) return [["issues"], ["events"]]
  if (t === "settings.changed") return [["settings"], ["events"], ["jobs"], ["profiles"]]
  if (t.startsWith("token.")) return [["tokens"], ["events"], ["session"]]
  if (t.startsWith("image.")) return ev.job_id ? [["images"], ["events"], ["job", ev.job_id]] : [["images"], ["events"]]
  return [["events"]]
}

export type LiveState = "connecting" | "live" | "offline"

export function useLiveEvents(): LiveState {
  const qc = useQueryClient()
  const [state, setState] = React.useState<LiveState>("connecting")
  React.useEffect(() => {
    let es: EventSource | null = null
    let closed = false
    const pending = new Map<string, readonly unknown[]>()
    let timer: number | undefined
    const flush = () => {
      timer = undefined
      for (const key of pending.values()) void qc.invalidateQueries({ queryKey: key })
      pending.clear()
    }
    const onEvent = (e: MessageEvent<string>) => {
      try {
        for (const k of keysFor(JSON.parse(e.data) as PitlaneEvent)) pending.set(JSON.stringify(k), k)
      } catch {
        return
      }
      timer ??= window.setTimeout(flush, 250)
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
