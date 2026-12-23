import * as React from "react"
import { Link, useParams } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { BotIcon, CircleDotIcon, CopyIcon, EyeOffIcon, HistoryIcon, LinkIcon, OctagonPauseIcon, PencilIcon, TagIcon, TriangleAlertIcon, UnlinkIcon, UserIcon } from "lucide-react"
import { toast } from "sonner"
import { useAppActions } from "@/components/app-actions"
import { Evidence } from "@/components/attachments"
import { Avatar, httpUrl, useCopy } from "@/components/bits"
import { failedText, PendingFiles, uploadAll, useFileDrop, usePendingFiles } from "@/components/issue-composer"
import { AssigneeAvatar, IssueLabel, IssueStatusIcon, PriorityIcon } from "@/components/issue-icons"
import { IssueDeps } from "@/components/issue-deps"
import { IssueLinks, LinkStatesProvider } from "@/components/issue-links"
import { AssigneePicker, LabelsPicker, PriorityMenu, StatusMenu } from "@/components/issue-pickers"
import { EmptyState, LoadError } from "@/components/load-error"
import { Markdown } from "@/components/markdown"
import { useKnown } from "@/components/new-issue-dialog"
import { Page } from "@/components/shell"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import { Textarea } from "@/components/ui/textarea"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { ApiError, isForbidden } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { Assignee, Attachment, Issue, IssueActivity } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatDateTime, plural } from "@/lib/format"
import { useHotkeys } from "@/lib/hotkeys"
import { assigneeName, blockedText, canSeeIssues, issueKeyOf, openBlockers, priorityLabel, statusLabel, useIssueProjects, useIssueUpdate } from "@/lib/issues"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

function When({ iso, now, className }: { iso: string; now: number; className?: string }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className={cn("text-faint tabular", className)}>{formatAgo(iso, now)}</span>
      </TooltipTrigger>
      <TooltipContent>{formatDateTime(iso)}</TooltipContent>
    </Tooltip>
  )
}

// ---- title and description ----

/**
 * An edit of the title or the description: the draft, and the revision the issue was at when the
 * edit started, which the save names. A change made meanwhile (elsewhere, or arriving live) makes
 * the server refuse the save (conflict) instead of overwriting it; the editor then says so and
 * offers the issue as it is now, or keeping the draft against it.
 */
function useFieldEdit(i: Issue, field: "title" | "body") {
  const update = useIssueUpdate()
  const [draft, setDraft] = React.useState<{ text: string; rev: number; from: string } | null>(null)
  const [conflict, setConflict] = React.useState(false)
  const current = field === "title" ? i.title : (i.body ?? "")
  const close = () => {
    setDraft(null)
    setConflict(false)
  }
  const save = () => {
    if (!draft || update.isPending || conflict) return
    const text = field === "title" ? draft.text.trim() : draft.text
    if (field === "title" && !text) return close()
    // Nothing typed (the text it started from), or the text it already has: nothing to send. A
    // change that arrived meanwhile shows once the editor closes.
    const same = (a: string, b: string) => (field === "title" ? a.trim() === b.trim() : a === b)
    if (same(text, draft.from) || same(text, current)) return close()
    update.mutate(
      { issue: i, patch: { [field]: text, revision: draft.rev } },
      {
        onSuccess: close,
        onError: (e) => {
          if (e instanceof ApiError && e.code === "conflict") setConflict(true)
        },
      },
    )
  }
  return {
    draft,
    conflict,
    pending: update.isPending,
    start: (text = current) => {
      setDraft({ text, rev: i.revision, from: text })
      setConflict(false)
    },
    setText: (text: string) => setDraft((d) => d && { ...d, text }),
    close,
    save,
    /** Drops the draft for the issue as it is now. */
    reload: () => {
      setDraft({ text: current, rev: i.revision, from: current })
      setConflict(false)
    },
    /** Keeps the draft, to be saved over what changed. */
    keep: () => {
      setDraft((d) => d && { ...d, rev: i.revision })
      setConflict(false)
    },
  }
}

/** Said in an editor whose save the server refused because the issue changed meanwhile. */
function ConflictNotice({ edit, what }: { edit: ReturnType<typeof useFieldEdit>; what: string }) {
  if (!edit.conflict) return null
  // mousedown would blur the field first (which saves the title): keep the focus where it is.
  const keepFocus = (e: React.MouseEvent) => e.preventDefault()
  return (
    <div role="alert" className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-1 rounded-md border border-st-lost/35 bg-st-lost/8 px-2.5 py-1.5 text-xs" data-edit-conflict>
      <TriangleAlertIcon className="size-3.5 shrink-0 text-st-lost" />
      <span className="text-foreground/90">The issue changed since you started editing its {what}.</span>
      <span className="ml-auto flex items-center gap-1">
        <Button variant="ghost" size="xs" onMouseDown={keepFocus} onClick={edit.reload} data-edit-reload>
          Reload
        </Button>
        <Button variant="ghost" size="xs" onMouseDown={keepFocus} onClick={edit.keep} data-edit-keep>
          Keep my {what}
        </Button>
      </span>
    </div>
  )
}

function Title({ issue: i, canEdit }: { issue: Issue; canEdit: boolean }) {
  const edit = useFieldEdit(i, "title")
  if (edit.draft) {
    return (
      <div>
        <Input
          value={edit.draft.text}
          autoFocus
          maxLength={200}
          aria-label="Title"
          onChange={(e) => edit.setText(e.target.value)}
          onBlur={edit.save}
          onKeyDown={(e) => {
            if (e.key === "Enter") edit.save()
            if (e.key === "Escape") edit.close()
          }}
          className="-mx-2 h-auto px-2 py-1 text-lg font-semibold tracking-[-0.01em] md:text-lg"
          data-title-input
        />
        <ConflictNotice edit={edit} what="title" />
      </div>
    )
  }
  return (
    <h1
      className={cn("-mx-2 rounded-md px-2 py-1 text-lg leading-snug font-semibold tracking-[-0.01em] text-pretty wrap-anywhere", canEdit && "cursor-text hover:bg-hover")}
      onClick={canEdit ? () => edit.start() : undefined}
      title={canEdit ? "Click to edit" : undefined}
      data-issue-title
    >
      {i.title}
    </h1>
  )
}

function Description({ issue: i, canEdit, attachments }: { issue: Issue; canEdit: boolean; attachments: Attachment[] }) {
  const edit = useFieldEdit(i, "body")
  if (edit.draft) {
    return (
      <div className="space-y-2" data-body-editor>
        <Textarea
          value={edit.draft.text}
          autoFocus
          rows={8}
          aria-label="Description"
          onChange={(e) => edit.setText(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) edit.save()
            if (e.key === "Escape") edit.close()
          }}
          className="max-h-[60vh] min-h-40 font-mono text-xs leading-5 md:text-xs"
        />
        <ConflictNotice edit={edit} what="description" />
        <div className="flex items-center justify-end gap-2">
          <span className="mr-auto text-2xs text-muted-foreground">Markdown</span>
          <Button variant="ghost" size="sm" onClick={edit.close}>
            Cancel
          </Button>
          <Button size="sm" onClick={edit.save} disabled={edit.pending || edit.conflict} data-save-body>
            Save
          </Button>
        </div>
      </div>
    )
  }
  return (
    <div className="group/body relative">
      {i.body ? (
        <div data-issue-body>
          <Markdown source={i.body} className="max-w-[76ch]" />
        </div>
      ) : canEdit ? (
        <button type="button" onClick={() => edit.start("")} className="text-sm text-muted-foreground hover:text-foreground">
          Add a description…
        </button>
      ) : (
        <p className="text-sm text-muted-foreground">No description.</p>
      )}
      {i.body && canEdit && (
        <>
          {/* Beside the text on a wide screen (shown on hover), under it on a phone. */}
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="icon-xs"
                onClick={() => edit.start()}
                className="absolute -top-1 right-0 text-muted-foreground opacity-0 group-hover/body:opacity-100 focus-visible:opacity-100 max-md:hidden"
                aria-label="Edit the description"
                data-edit-body
              >
                <PencilIcon />
              </Button>
            </TooltipTrigger>
            <TooltipContent>Edit the description</TooltipContent>
          </Tooltip>
          <Button variant="ghost" size="xs" onClick={() => edit.start()} className="mt-1 -ml-2 text-muted-foreground md:hidden">
            <PencilIcon />
            Edit description
          </Button>
        </>
      )}
      {attachments.length > 0 && (
        <div className="mt-4" data-body-attachments>
          <Evidence attachments={attachments} />
        </div>
      )}
    </div>
  )
}

// ---- activity ----

const asStr = (v: unknown) => (typeof v === "string" ? v : "")
const asList = (v: unknown) => (Array.isArray(v) ? (v as unknown[]).map(String) : [])
const who = (a: unknown) => (a && typeof a === "object" ? assigneeName(a as Assignee) : "")

function linkText(kind: string, ref: string) {
  if (kind === "pr") return ref.replace(/^pr:/, "#")
  if (kind === "branch") return ref.replace(/^branch:/, "")
  if (kind === "job") return `job ${ref.slice(0, 8)}`
  return `approval ${ref}`
}

/** One change, as a line: an icon, who did what, when. */
function Change({ e, now }: { e: IssueActivity; now: number }) {
  const d = e.data ?? {}
  let icon: React.ReactNode = <CircleDotIcon className="size-3.5 text-muted-foreground" />
  let text: React.ReactNode = e.kind
  const b = (s: React.ReactNode) => <span className="font-medium text-foreground">{s}</span>
  switch (e.kind) {
    case "created":
      text = <>created the issue{asStr(d.imported_from) && <> (imported from {asStr(d.imported_from)})</>}</>
      break
    case "status":
      icon = <IssueStatusIcon status={asStr(d.to)} />
      text = <>moved it from {b(statusLabel(asStr(d.from)))} to {b(statusLabel(asStr(d.to)))}</>
      break
    case "priority":
      icon = <PriorityIcon priority={asStr(d.to)} />
      text = asStr(d.to) === "none" ? <>removed the priority</> : <>set the priority to {b(priorityLabel(asStr(d.to)))}</>
      break
    case "assignee": {
      const to = d.to as Assignee | null
      icon = to?.kind === "agent" ? <BotIcon className="size-3.5 text-muted-foreground" /> : <UserIcon className="size-3.5 text-muted-foreground" />
      text = to ? (
        <>
          assigned it to {b(who(to))}
          {to.kind === "agent" && (to.session_title || to.session) && <> · {to.session_title || to.session}</>}
        </>
      ) : (
        <>unassigned {b(who(d.from))}</>
      )
      break
    }
    case "labels": {
      const added = asList(d.added)
      const removed = asList(d.removed)
      icon = <TagIcon className="size-3.5 text-muted-foreground" />
      text = (
        <>
          {added.length > 0 && <>added {b(added.join(", "))}</>}
          {added.length > 0 && removed.length > 0 && " and "}
          {removed.length > 0 && <>removed {b(removed.join(", "))}</>}
        </>
      )
      break
    }
    case "title":
      icon = <PencilIcon className="size-3.5 text-muted-foreground" />
      text = <>renamed it from <span className="line-through decoration-faint">{asStr(d.from)}</span></>
      break
    case "body_edited":
      icon = <PencilIcon className="size-3.5 text-muted-foreground" />
      text = <>edited the description</>
      break
    case "linked":
      icon = <LinkIcon className="size-3.5 text-muted-foreground" />
      text = <>{asStr(d.source) === "auto" ? "linked (automatically)" : "linked"} {b(linkText(asStr(d.kind), asStr(d.ref)))}</>
      break
    case "unlinked":
      icon = <UnlinkIcon className="size-3.5 text-muted-foreground" />
      text = <>unlinked {b(linkText(asStr(d.kind), asStr(d.ref)))}</>
      break
    case "closed_by":
      icon = <IssueStatusIcon status="done" />
      text = <>closed it with {b(asStr(d.ref).replace(/^pr:/, "#"))}</>
      break
    case "blocked_by":
    case "blocks": {
      const other = <Link to="/issues/$key" params={{ key: asStr(d.issue) }} className="font-mono font-medium text-foreground hover:underline">{asStr(d.issue)}</Link>
      icon = <OctagonPauseIcon className="size-3.5 text-muted-foreground" />
      const removed = d.removed === true
      text =
        e.kind === "blocked_by" ? (
          removed ? <>removed that it waits for {other}</> : <>marked it as blocked by {other}</>
        ) : removed ? (
          <>removed that {other} waits for it</>
        ) : (
          <>marked it as blocking {other}</>
        )
      break
    }
  }
  return (
    <li className="flex min-w-0 items-start gap-2.5 py-1 text-xs text-muted-foreground" data-activity={e.kind} data-seq={e.seq}>
      <span className="grid h-4 w-[18px] shrink-0 place-items-center">{icon}</span>
      <span className="min-w-0 leading-4 wrap-anywhere">
        <span className="font-medium text-foreground/90">{e.by}</span> {text} · <When iso={e.at} now={now} />
      </span>
    </li>
  )
}

function Comment({ e, now, attachments }: { e: IssueActivity; now: number; attachments: Attachment[] }) {
  return (
    <li className="py-1.5" data-activity="comment" data-seq={e.seq}>
      <div className="rounded-lg border bg-card px-3 pt-2 pb-2.5">
        <div className="mb-1 flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
          <Avatar name={e.by} className="size-4 text-[8px]" />
          <span className="truncate font-medium text-foreground/90" title={e.by}>
            {e.by}
          </span>
          <When iso={e.at} now={now} className="shrink-0 whitespace-nowrap" />
        </div>
        <div data-comment-body><Markdown source={e.body ?? ""} /></div>
        {attachments.length > 0 && <Evidence attachments={attachments} className="mt-3" />}
      </div>
    </li>
  )
}

/** The first seq missing below the latest of these (sorted) entries' seqs: seqs count from 1
 * without gaps, so a jump means entries not read yet. */
function gapBelow(entries: IssueActivity[]): number | undefined {
  for (let n = entries.length - 1; n > 0; n--) if (entries[n]!.seq - entries[n - 1]!.seq > 1) return entries[n]!.seq
  return undefined
}

/**
 * The issue's activity, oldest first. issues.get sends the latest entries; "Show earlier
 * activity" reads the ones before the first shown (before=<seq>). From then on every entry read
 * is kept, merged with each new latest window by seq: when new entries push the window up, the
 * ones it no longer holds stay, and any entries between are read, so none goes missing.
 */
function Activity({ issue: i, now }: { issue: Issue; now: number }) {
  const [kept, setKept] = React.useState<{ entries: Map<number, IssueActivity>; attachments: Map<string, Attachment> } | null>(null)
  const [reading, setReading] = React.useState(false)
  const tried = React.useRef<number | null>(null)
  React.useEffect(() => setKept(null), [i.key])
  const latest = i.activity ?? []
  const entries = React.useMemo(() => {
    if (!kept) return latest
    const all = new Map(kept.entries)
    for (const e of latest) all.set(e.seq, e)
    return [...all.values()].sort((a, b) => a.seq - b.seq)
  }, [kept, latest])
  const keep = (es: IssueActivity[], as: Attachment[]) =>
    setKept((cur) => {
      const next = { entries: new Map(cur?.entries), attachments: new Map(cur?.attachments) }
      for (const e of es) next.entries.set(e.seq, e)
      for (const a of as) next.attachments.set(a.id, a)
      return next
    })
  const read = async (before: number) => {
    setReading(true)
    try {
      const r = await api.issuesGet(i.key, { before })
      keep([...latest, ...(r.activity ?? []).filter((e) => e.seq < before)], [...(i.attachments ?? []), ...(r.attachments ?? [])])
    } catch (e) {
      toastError(e, "Could not read earlier activity")
    } finally {
      setReading(false)
    }
  }
  // Once earlier entries are kept, each latest window joins them, and a gap is read.
  React.useEffect(() => {
    if (!kept) return
    if (latest.some((e) => !kept.entries.has(e.seq))) keep(latest, i.attachments ?? [])
    const gap = gapBelow(entries)
    // A gap read once and still there (the read failed) waits for the next change.
    if (gap !== undefined && !reading && tried.current !== gap) {
      tried.current = gap
      void read(gap)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [latest, kept, reading])
  const more = (entries[0]?.seq ?? 1) > 1
  const byRound = new Map<number, Attachment[]>()
  const seen = new Set<string>()
  for (const a of [...(i.attachments ?? []), ...(kept?.attachments.values() ?? [])]) {
    if (seen.has(a.id)) continue
    seen.add(a.id)
    ;(byRound.get(a.round) ?? byRound.set(a.round, []).get(a.round)!).push(a)
  }
  return (
    <>
      {more && (
        <button
          type="button"
          onClick={() => void read(entries[0]!.seq)}
          disabled={reading}
          className="mb-1 flex h-7 items-center gap-2 rounded-md px-1 text-xs text-muted-foreground hover:text-foreground disabled:opacity-60"
          data-earlier-activity
        >
          <HistoryIcon className="size-3.5" />
          {reading ? "Reading earlier activity…" : "Show earlier activity"}
        </button>
      )}
      <ol className="space-y-0.5" data-activity-stream>
        {entries.map((e) => (e.kind === "comment" ? <Comment key={e.seq} e={e} now={now} attachments={byRound.get(e.seq) ?? []} /> : <Change key={e.seq} e={e} now={now} />))}
      </ol>
    </>
  )
}

/**
 * A comment in Markdown; screenshots pasted or dropped in are uploaded to it once it exists. One
 * that fails stays, marked, to be retried on that comment (or discarded); the others are attached.
 */
function Composer({ issue: i }: { issue: Issue }) {
  const qc = useQueryClient()
  const { session } = useSession()
  const [body, setBody] = React.useState("")
  // The comment whose screenshots failed to upload: Retry sends them to it.
  const [retryFor, setRetryFor] = React.useState<number | null>(null)
  const pending = usePendingFiles()
  const drop = useFileDrop(pending.add, retryFor === null)
  const settle = (failed: Awaited<ReturnType<typeof uploadAll>>, seq: number) => {
    if (failed.length) {
      pending.keepFailed(failed)
      setRetryFor(seq)
      toastError(failed[0]!.error, failedText(failed))
    } else {
      pending.clear()
      setRetryFor(null)
    }
  }
  const send = useMutation({
    mutationFn: async () => {
      const c = await api.issuesComment(i.key, body.trim())
      return { seq: c.seq, failed: await uploadAll(i.key, pending.files, c.seq) }
    },
    onSuccess: ({ seq, failed }) => {
      setBody("")
      settle(failed, seq)
    },
    onError: (e) => toastError(e, "Could not comment"),
    onSettled: () => qc.invalidateQueries({ queryKey: q.issue(i.key).queryKey }),
  })
  const retry = useMutation({
    mutationFn: async (seq: number) => ({ seq, failed: await uploadAll(i.key, pending.files, seq) }),
    onSuccess: ({ seq, failed }) => settle(failed, seq),
    onSettled: () => qc.invalidateQueries({ queryKey: q.issue(i.key).queryKey }),
  })
  const busy = send.isPending || retry.isPending
  const ok = body.trim().length > 0 && !busy && retryFor === null
  return (
    <div className="mt-3 flex gap-2.5" data-composer>
      <Avatar name={session.user} className="mt-2 hidden sm:inline-flex" />
      <div className={cn("min-w-0 flex-1 rounded-lg border bg-card transition-colors focus-within:border-ring focus-within:ring-3 focus-within:ring-ring/50", drop.dragging && "border-ring ring-3 ring-ring/50")} {...drop.frame}>
        <Textarea
          value={body}
          onChange={(e) => setBody(e.target.value)}
          onPaste={drop.onPaste}
          onKeyDown={(e) => {
            if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && ok) send.mutate()
            if (e.key === "Escape") e.currentTarget.blur()
          }}
          rows={3}
          placeholder="Leave a comment… (Markdown; paste or drop screenshots)"
          aria-label="Comment"
          className="min-h-20 border-0 bg-transparent shadow-none focus-visible:ring-0 dark:bg-transparent"
          data-comment-input
        />
        <PendingFiles files={pending.files} onRemove={pending.remove} className="px-2.5 pb-2" />
        {retryFor !== null ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 border-t px-2.5 py-1.5 text-xs" data-upload-failed>
            <TriangleAlertIcon className="size-3.5 shrink-0 text-st-failed" />
            <span className="min-w-0 flex-1 text-foreground/90">Your comment is posted; {plural(pending.files.length, "file")} could not be attached to it.</span>
            <Button
              variant="ghost"
              size="sm"
              className="h-7"
              disabled={busy}
              onClick={() => {
                pending.clear()
                setRetryFor(null)
              }}
            >
              Discard
            </Button>
            <Button size="sm" className="h-7" disabled={busy || pending.files.length === 0} onClick={() => retry.mutate(retryFor)} data-retry-upload>
              {retry.isPending ? "Attaching…" : "Retry"}
            </Button>
          </div>
        ) : (
          <div className="flex items-center gap-2 border-t px-2.5 py-1.5">
            <span className="hidden items-center gap-1 text-2xs text-muted-foreground sm:flex">
              <Kbd>⌘</Kbd>
              <Kbd>↵</Kbd> to send
            </span>
            <Button size="sm" className="ml-auto h-7" disabled={!ok} onClick={() => send.mutate()} data-send-comment>
              {send.isPending ? "Sending…" : "Comment"}
            </Button>
          </div>
        )}
      </div>
    </div>
  )
}

// ---- side panel ----

/** A label in a column of its own and its value beside it: the fields, and (meta) the history
 * lines under the links. */
function Prop({ k, meta, children }: { k: string; meta?: string; children: React.ReactNode }) {
  return (
    <div className={cn("grid grid-cols-[84px_minmax(0,1fr)] gap-2", meta ? "items-baseline text-xs text-muted-foreground" : "items-center py-px text-sm")} data-issue-meta={meta}>
      <dt className="text-xs text-muted-foreground">{k}</dt>
      <dd className="min-w-0">{children}</dd>
    </div>
  )
}

const valueClass = "-mx-1.5 flex h-7 w-full min-w-0 items-center gap-2 rounded-md px-1.5 text-left text-sm outline-none"
const editClass = "hover:bg-hover focus-visible:bg-hover focus-visible:ring-2 focus-visible:ring-ring data-[state=open]:bg-hover"

function Fields({ issue: i, canEdit }: { issue: Issue; canEdit: boolean }) {
  const update = useIssueUpdate()
  const { session } = useSession()
  const known = useKnown(i.project)
  const set = (patch: Parameters<typeof update.mutate>[0]["patch"]) => update.mutate({ issue: i, patch })
  const blockers = openBlockers(i)
  // Moving a blocked issue on is allowed; it is said, never refused.
  const setStatus = (s: string) => {
    if (blockers.length > 0 && (s === "in_progress" || s === "in_review"))
      toast.warning(`${i.key} is still blocked`, { description: `It waits for ${blockers.map((d) => d.key).join(", ")}.` })
    set({ status: s })
  }
  const a = i.assignee
  const labels = i.labels ?? []
  const status = (
    <>
      <IssueStatusIcon status={i.status} />
      <span className="truncate">{statusLabel(i.status)}</span>
    </>
  )
  const priority = (
    <>
      <PriorityIcon priority={i.priority} />
      <span className={cn("truncate", i.priority === "none" && "text-muted-foreground")}>{priorityLabel(i.priority)}</span>
    </>
  )
  const assignee = (
    <>
      <AssigneeAvatar a={a} tooltip={false} />
      {a ? (
        <span className="min-w-0 truncate">
          {assigneeName(a)}
          {a.kind === "agent" && (a.session_title || a.session) && <span className="text-muted-foreground"> · {a.session_title || a.session}</span>}
        </span>
      ) : (
        <span className="text-muted-foreground">No one</span>
      )}
    </>
  )
  const labelList =
    labels.length > 0 ? (
      <span className="flex min-w-0 flex-wrap gap-1 py-1">
        {labels.map((l) => (
          <IssueLabel key={l} label={l} />
        ))}
      </span>
    ) : (
      <span className="text-muted-foreground">None</span>
    )
  const agentLink = a?.kind === "agent" ? httpUrl(a.link) : undefined
  return (
    <dl className="grid grid-cols-1 gap-0.5" data-issue-fields>
      <Prop k="Status">
        {canEdit ? (
          <StatusMenu value={i.status} onChange={setStatus}>
            <button type="button" className={cn(valueClass, editClass)} data-field="status">
              {status}
            </button>
          </StatusMenu>
        ) : (
          <span className={valueClass}>{status}</span>
        )}
        {blockers.length > 0 && (
          <p className={cn("flex items-center gap-1.5 pt-0.5 pb-1 text-xs", i.status === "in_progress" || i.status === "in_review" ? "text-st-lost" : "text-muted-foreground")} data-blocked-note>
            {i.status === "in_progress" || i.status === "in_review" ? <TriangleAlertIcon className="size-3.5 shrink-0" /> : <OctagonPauseIcon className="size-3.5 shrink-0" />}
            {i.status === "in_progress" || i.status === "in_review" ? `Started while ${blockedText(blockers.length).toLowerCase()}` : blockedText(blockers.length)}
          </p>
        )}
      </Prop>
      <Prop k="Priority">
        {canEdit ? (
          <PriorityMenu value={i.priority} onChange={(p) => set({ priority: p })}>
            <button type="button" className={cn(valueClass, editClass)} data-field="priority">
              {priority}
            </button>
          </PriorityMenu>
        ) : (
          <span className={valueClass}>{priority}</span>
        )}
      </Prop>
      <Prop k="Assignee">
        <div className="flex min-w-0 items-center">
          {canEdit ? (
            <AssigneePicker value={a?.kind === "person" ? (a.name ?? "") : a ? "" : "none"} me={session.user} people={known.people} onChange={(v) => set({ assignee: v })}>
              <button type="button" className={cn(valueClass, editClass)} data-field="assignee">
                {assignee}
              </button>
            </AssigneePicker>
          ) : (
            <span className={valueClass}>{assignee}</span>
          )}
          {agentLink && (
            <a href={agentLink} target="_blank" rel="noopener noreferrer" className="ml-1 shrink-0 text-2xs text-muted-foreground hover:text-foreground">
              session
            </a>
          )}
        </div>
      </Prop>
      <Prop k="Labels">
        {canEdit ? (
          <LabelsPicker value={labels} known={known.labels} onToggle={(l, on) => set(on ? { add_labels: [l] } : { remove_labels: [l] })}>
            <button type="button" className={cn(valueClass, editClass, "h-auto min-h-7")} data-field="labels">
              {labelList}
            </button>
          </LabelsPicker>
        ) : (
          <span className={cn(valueClass, "h-auto min-h-7")}>{labelList}</span>
        )}
      </Prop>
    </dl>
  )
}

function SidePanel({ issue: i, canEdit, now }: { issue: Issue; canEdit: boolean; now: number }) {
  return (
    <div>
      <section className="border-b px-4 py-3.5">
        <Fields issue={i} canEdit={canEdit} />
      </section>
      <IssueDeps issue={i} canEdit={canEdit} />
      <section className="border-b px-4 py-3.5">
        <h2 className="mb-2 text-xs font-medium text-muted-foreground">Links</h2>
        <IssueLinks issue={i} now={now} />
      </section>
      <section className="px-4 py-3.5">
        <dl className="grid grid-cols-1 gap-1">
          <Prop k="Created by" meta="created">
            <span className="wrap-anywhere text-foreground/85">{i.created_by}</span> <span className="text-faint">·</span> <When iso={i.created_at} now={now} className="text-foreground/85" />
          </Prop>
          <Prop k="Updated" meta="updated">
            <When iso={i.updated_at} now={now} className="text-foreground/85" />
          </Prop>
          {i.closed_at && (
            <Prop k="Closed" meta="closed">
              <When iso={i.closed_at} now={now} className="text-foreground/85" />
            </Prop>
          )}
          {i.external && (
            <Prop k="Imported from" meta="imported">
              {httpUrl(i.external.url) ? (
                <a href={httpUrl(i.external.url)} target="_blank" rel="noopener noreferrer" className="wrap-anywhere text-foreground/85 hover:text-foreground">
                  {i.external.system} {i.external.id}
                </a>
              ) : (
                <span className="wrap-anywhere text-foreground/85">{`${i.external.system} ${i.external.id}`}</span>
              )}
            </Prop>
          )}
        </dl>
      </section>
    </div>
  )
}

// ---- page ----

const WIDE = "(min-width: 1024px)"

/** Whether the side panel fits beside the issue (Tailwind's lg). */
function useWide() {
  const [wide, setWide] = React.useState(() => window.matchMedia(WIDE).matches)
  React.useEffect(() => {
    const mql = window.matchMedia(WIDE)
    const onChange = () => setWide(mql.matches)
    mql.addEventListener("change", onChange)
    return () => mql.removeEventListener("change", onChange)
  }, [])
  return wide
}

export function IssuePage() {
  const { key } = useParams({ from: "/app/issues/$key" })
  const issue = useQuery(q.issue(key))
  const now = useNow(30_000)
  const { can, session } = useSession()
  const allProjects = useQuery(q.projects())
  const { copy } = useCopy()
  const { newIssue } = useAppActions()
  const projects = useIssueProjects()
  const wide = useWide()
  useHotkeys([...(newIssue ? [{ keys: "c", handler: () => newIssue({ project: issue.data?.project }) }] : [])], [newIssue, issue.data?.project])
  const crumbs = [{ label: "Issues", to: "/issues" }, { label: <span className="font-mono text-xs">{key.toUpperCase()}</span> }]

  // The server answers not_found for an issue of a project this login may not read, as for one
  // that does not exist; projects are listed to read logins, so the key's project says which.
  const prefix = key.toUpperCase().split("-")[0]
  const hidden =
    issue.error instanceof ApiError && issue.error.status === 404 ? (allProjects.data ?? []).find((p) => issueKeyOf(p) === prefix && !canSeeIssues(p, session.scopes)) : undefined
  if (hidden) {
    const expose = hidden.spec.issues?.expose || "submit"
    return (
      <Page crumbs={crumbs}>
        <div className="p-4">
          <EmptyState icon={EyeOffIcon} title={`${key.toUpperCase()} is not shown to this login`}>
            <p className="max-w-md text-sm text-muted-foreground" data-issues-hidden>
              The issues of project {hidden.name} are visible to {expose} and above; this login has {(session.scopes ?? []).join(", ")}. Next:{" "}
              {can("submit") ? `log in with a token with ${expose} scope.` : `ask an admin to set issues.expose: read in project ${hidden.name}.`}
            </p>
          </EmptyState>
        </div>
      </Page>
    )
  }
  if (isForbidden(issue.error)) {
    return (
      <Page crumbs={crumbs}>
        <div className="p-4">
          <EmptyState icon={EyeOffIcon} title={`${key.toUpperCase()} is not shown to this login`}>
            <p className="max-w-md text-sm text-muted-foreground" data-issues-hidden>
              {issue.error.message}. {issue.error.next && <>Next: {issue.error.next}.</>}
            </p>
          </EmptyState>
        </div>
      </Page>
    )
  }
  if (issue.error instanceof ApiError && issue.error.status === 404) {
    return (
      <Page crumbs={crumbs}>
        <div className="flex flex-col items-center gap-2 py-24 text-center">
          <p className="text-sm font-medium">Issue not found</p>
          <p className="text-sm text-muted-foreground">
            No issue has id <span className="font-mono">{key.toUpperCase()}</span>.
          </p>
          <Button asChild variant="outline" size="sm">
            <Link to="/issues">Back to the issues</Link>
          </Button>
        </div>
      </Page>
    )
  }
  if (issue.isError) {
    return (
      <Page crumbs={crumbs}>
        <div className="p-4">
          <LoadError error={issue.error} what={key} />
        </div>
      </Page>
    )
  }
  if (!issue.data) {
    return (
      <Page crumbs={crumbs}>
        <div className="space-y-3 p-6">
          <Skeleton className="h-4 w-24" />
          <Skeleton className="h-6 w-96" />
          <Skeleton className="h-40 w-full max-w-2xl" />
        </div>
      </Page>
    )
  }
  const i = issue.data
  const canEdit = can("submit")
  const body = (i.attachments ?? []).filter((a) => a.round === 0)
  return (
    <Page crumbs={[{ label: "Issues", to: "/issues" }, { label: <span className="font-mono text-xs">{i.key}</span> }]} className="flex flex-col overflow-y-auto lg:overflow-hidden">
      <LinkStatesProvider projects={(projects ?? []).filter((p) => p.name === i.project)}>
        <div className="grid min-h-0 flex-1 grid-cols-1 lg:grid-cols-[minmax(0,1fr)_300px]" data-issue-page={i.key}>
          <div className="min-h-0 min-w-0 lg:overflow-y-auto">
            <div className="mx-auto max-w-3xl px-4 pt-4 pb-8 md:px-6 md:pt-5">
              <div className="flex items-center gap-1.5">
                <span className="font-mono text-xs text-muted-foreground" data-issue-key>
                  {i.key}
                </span>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button variant="ghost" size="icon-xs" className="text-muted-foreground" onClick={() => copy(i.key, `${i.key} copied`)} aria-label="Copy the id">
                      <CopyIcon />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>Copy {i.key}: mention it in branches, commits and pull requests</TooltipContent>
                </Tooltip>
                <span className="ml-auto min-w-0 truncate text-2xs text-faint">{i.project}</span>
              </div>
              <div className="mt-0.5 mb-3">
                <Title issue={i} canEdit={canEdit} />
              </div>
              {/* On a narrow screen the fields come first, under the title. */}
              {!wide && (
                <div className="-mx-4 mb-4 border-y md:-mx-6">
                  <SidePanel issue={i} canEdit={canEdit} now={now} />
                </div>
              )}
              <Description issue={i} canEdit={canEdit} attachments={body} />
              <section className="mt-6 border-t pt-4" aria-label="Activity">
                <h2 className="mb-2 text-xs font-medium text-muted-foreground">Activity</h2>
                <Activity issue={i} now={now} />
                {canEdit && <Composer issue={i} />}
              </section>
            </div>
          </div>
          {wide && (
            <aside className="min-h-0 overflow-y-auto border-l">
              <SidePanel issue={i} canEdit={canEdit} now={now} />
            </aside>
          )}
        </div>
      </LinkStatesProvider>
    </Page>
  )
}
