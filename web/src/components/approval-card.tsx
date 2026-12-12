import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  BotIcon,
  CheckIcon,
  ChevronDownIcon,
  ChevronRightIcon,
  ExternalLinkIcon,
  GitBranchIcon,
  GitPullRequestIcon,
  HistoryIcon,
  MessageSquareIcon,
  TriangleAlertIcon,
} from "lucide-react"
import { toast } from "sonner"
import { Evidence, orderedImages, type View } from "@/components/attachments"
import { DraftMarks, MarksView, marksCount, numbered, type DraftMark } from "@/components/marks"
import { Avatar, CommitChip, httpUrl, SubjectRef } from "@/components/bits"
import { CollapsibleMarkdown, Markdown } from "@/components/markdown"
import { Button } from "@/components/ui/button"
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible"
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog"
import { Textarea } from "@/components/ui/textarea"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import { ApiError } from "@/lib/api/http"
import type { Approval, ApprovalEntry, Attachment } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatDateTime, plural, shortSha } from "@/lib/format"
import { cn } from "@/lib/utils"

// ---- state ----

const STATE: Record<string, { label: string; cls: string; dot: string }> = {
  draft: { label: "Draft", cls: "text-muted-foreground", dot: "bg-st-queued" },
  pending: { label: "Needs approval", cls: "text-foreground", dot: "bg-st-lost" },
  approved: { label: "Approved", cls: "text-st-passed", dot: "bg-st-passed" },
  changes_requested: { label: "Changes requested", cls: "text-st-failed", dot: "bg-st-failed" },
}

function ApprovalStateBadge({ a, className }: { a: Approval; className?: string }) {
  const s = STATE[a.state] ?? STATE.draft!
  return (
    <span className={cn("inline-flex h-5 shrink-0 items-center gap-1.5 rounded-[5px] border border-border px-1.5 text-2xs font-medium whitespace-nowrap", s.cls, className)} data-approval-state={a.state}>
      <span className={cn("size-1.5 rounded-full", s.dot)} />
      {a.state === "pending" && a.stale ? "Pending (stale)" : s.label}
    </span>
  )
}

const approvalTitle = (a: Approval) => a.title || a.branch || a.subject

// ---- deciding ----

function Decide({ a, marks }: { a: Approval; marks: DraftMark[] }) {
  const qc = useQueryClient()
  const [mode, setMode] = React.useState<"idle" | "changes">("idle")
  const [comment, setComment] = React.useState("")
  const ref = React.useRef<HTMLTextAreaElement>(null)
  const what = a.pr ? `#${a.pr}` : approvalTitle(a)
  // Changes requested need something said: the comment, or a mark's.
  const said = !!comment.trim() || marks.some((x) => x.text?.trim())
  const m = useMutation({
    mutationFn: (decision: "approved" | "changes_requested") =>
      api.approvalsDecide(a.project, a.subject, {
        decision,
        comment: comment.trim() || undefined,
        request: a.request ?? 0,
        evidence: a.evidence,
        head_sha: a.head_sha,
        marks: marks.length ? marks.map(({ id: _, ...x }) => x) : undefined,
      }),
    onSuccess: (r) => {
      // Off the pending list at once; the approval.decided event refreshes the rest.
      qc.setQueryData<Approval[]>(q.approvals().queryKey, (old) => old?.filter((x) => x.id !== r.id))
      toast(r.state === "approved" ? `Approved ${what}` : `Asked for changes on ${what}`, {
        description: r.state === "approved" ? "The agent's wait ends with approval." : marks.length ? "The agent reads your comment and marks." : "The agent reads your comment.",
      })
    },
    onError: (e) => {
      if (e instanceof ApiError && e.code === "conflict") void qc.invalidateQueries({ queryKey: ["approvals"] })
      toastError(e, "Could not record the decision")
    },
  })
  React.useEffect(() => {
    if (mode === "changes") ref.current?.focus()
  }, [mode])
  return (
    <div
      data-decide
      className="sticky bottom-0 z-10 -mx-4 -mb-4 border-t bg-background/95 px-4 pt-3 pb-[max(env(safe-area-inset-bottom),12px)] backdrop-blur supports-[backdrop-filter]:bg-background/80 md:static md:mx-0 md:mb-0 md:border-t-0 md:bg-transparent md:p-0 md:backdrop-blur-none"
    >
      {marks.length > 0 && (
        <p className="mb-2 text-xs text-muted-foreground" data-marks-count={marks.length}>
          {marksCount(marks.length)} on the screenshots go{marks.length === 1 ? "es" : ""} with your decision{mode === "changes" ? "" : ", also with Approve (as notes)"}.
        </p>
      )}
      {mode === "changes" && (
        <div className="mb-2.5 space-y-1.5">
          <Textarea
            ref={ref}
            value={comment}
            onChange={(e) => setComment(e.target.value)}
            maxLength={8192}
            rows={3}
            placeholder={marks.length ? "Anything else? Your marks go with it. The agent reads this." : "What should change? The agent reads this. Mark spots on the screenshots to point at them."}
            aria-label="What should change"
            onKeyDown={(e) => {
              if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && said) m.mutate("changes_requested")
              if (e.key === "Escape") setMode("idle")
            }}
          />
        </div>
      )}
      <div className="grid grid-cols-2 gap-2 md:flex md:justify-end">
        {mode === "changes" ? (
          <>
            <Button variant="outline" className="h-10 md:h-8" onClick={() => setMode("idle")} disabled={m.isPending}>
              Cancel
            </Button>
            <Button variant="destructive" className="h-10 md:h-8" disabled={!said || m.isPending} onClick={() => m.mutate("changes_requested")} data-send-changes>
              <MessageSquareIcon />
              Request changes
            </Button>
          </>
        ) : (
          <>
            <Button variant="outline" className="h-10 md:h-8" onClick={() => setMode("changes")} disabled={m.isPending}>
              <MessageSquareIcon />
              Request changes
            </Button>
            <Button className="h-10 md:h-8" onClick={() => m.mutate("approved")} disabled={m.isPending} data-approve>
              <CheckIcon />
              Approve
            </Button>
          </>
        )}
      </div>
    </div>
  )
}

function Withdraw({ a, request }: { a: Approval; request: number }) {
  const qc = useQueryClient()
  const [open, setOpen] = React.useState(false)
  const [reason, setReason] = React.useState("")
  const m = useMutation({
    mutationFn: () => api.approvalsWithdraw(a.project, a.subject, request, reason.trim()),
    onSuccess: () => {
      setOpen(false)
      toast("Approval request withdrawn")
    },
    onError: (e) => toastError(e, "Could not withdraw the request"),
    onSettled: () => qc.invalidateQueries({ queryKey: ["approvals"] }),
  })
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button size="sm" variant="ghost">Withdraw</Button>
      </DialogTrigger>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Withdraw approval request?</DialogTitle>
          <DialogDescription>
            The request for <span className="wrap-anywhere">{a.subject}</span> will return to draft with its attachments and history. This won’t post a pull request comment.
          </DialogDescription>
        </DialogHeader>
        <Textarea aria-label="Reason" placeholder="Reason (optional)" value={reason} onChange={(e) => setReason(e.target.value)} maxLength={8192} />
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="outline" disabled={m.isPending}>Cancel</Button>
          </DialogClose>
          <Button onClick={() => m.mutate()} disabled={m.isPending}>Withdraw</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// ---- history ----

function Entry({ e, now }: { e: ApprovalEntry; now: number }) {
  const verb = e.kind === "withdrawn"
    ? "withdrew the request"
    : e.kind === "requested"
      ? e.source === "label" ? "labelled for approval" : "asked for approval"
      : e.decision === "approved" ? "approved" : "requested changes"
  return (
    <li className="relative pb-3 pl-5 last:pb-0" data-entry={e.seq}>
      <span className={cn("absolute top-1.5 left-0 size-2 rounded-full ring-2 ring-background", e.kind !== "decided" ? "bg-st-queued" : e.decision === "approved" ? "bg-st-passed" : "bg-st-failed")} />
      <div className="flex flex-wrap items-center gap-x-1.5 text-xs">
        <span className="font-medium text-foreground">{e.by}</span>
        <span className="text-muted-foreground">{verb}</span>
        {e.head_sha && <span className="font-mono text-2xs text-faint">at {shortSha(e.head_sha)}</span>}
        <Tooltip>
          <TooltipTrigger asChild>
            <span className="text-faint tabular">· {formatAgo(e.at, now)}</span>
          </TooltipTrigger>
          <TooltipContent>{formatDateTime(e.at)}</TooltipContent>
        </Tooltip>
        {e.round > 1 && <span className="text-faint">· round {e.round}</span>}
      </div>
      {e.reason && <p className="mt-1 border-l-2 pl-2.5 text-xs whitespace-pre-wrap wrap-anywhere">{e.reason}</p>}
      {e.comment && <Markdown source={e.comment} className="mt-1 border-l-2 pl-2.5 text-xs leading-5 text-foreground/80" />}
      {(e.marks?.length ?? 0) > 0 && (
        <ol className="mt-1 space-y-0.5 border-l-2 pl-2.5 text-xs leading-5 text-foreground/80" data-entry-marks>
          {e.marks!.map((m) => (
            <li key={m.n} className="wrap-anywhere">
              <span className="font-medium tabular">{m.n}.</span> <span className="text-muted-foreground">{m.screenshot}:</span> {m.text || <span className="text-muted-foreground italic">No comment</span>}
            </li>
          ))}
        </ol>
      )}
    </li>
  )
}

/** Every request, withdrawal and decision, newest first; read when opened (lists carry no history). */
function History({ a, now }: { a: Approval; now: number }) {
  const [open, setOpen] = React.useState(false)
  const full = useQuery({ ...q.approval(a.project, a.subject), enabled: open && !a.history })
  const entries = a.history ?? full.data?.history ?? []
  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <CollapsibleTrigger className="group flex items-center gap-1.5 text-xs text-muted-foreground hover:text-foreground" data-history-toggle>
        <HistoryIcon className="size-3.5" />
        History{a.round > 1 ? ` · round ${a.round}` : ""}
        <ChevronDownIcon className="size-3.5 transition-transform group-data-[state=open]:rotate-180" />
      </CollapsibleTrigger>
      <CollapsibleContent>
        {entries.length > 0 ? (
          <ol className="mt-3 border-l border-border/70 [&>li]:-ml-[4.5px]" data-history>
            {[...entries].reverse().map((e) => (
              <Entry key={e.seq} e={e} now={now} />
            ))}
          </ol>
        ) : (
          <p className="mt-2 text-xs text-faint">{full.isError ? "Could not load the history." : "Loading…"}</p>
        )}
      </CollapsibleContent>
    </Collapsible>
  )
}

// ---- the card ----

function Meta({ a, now }: { a: Approval; now: number }) {
  const ag = a.agent
  const link = httpUrl(ag?.link)
  const agentLabel = ag ? [ag.agent, ag.session_title || ag.session].filter(Boolean).join(" · ") : ""
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
      {a.branch && (
        <span className="inline-flex min-w-0 items-center gap-1" title={a.branch}>
          <GitBranchIcon className="size-3 shrink-0 text-faint" />
          <span className="max-w-56 truncate font-mono text-2xs">{a.branch}</span>
        </span>
      )}
      {agentLabel && (
        <span className="inline-flex min-w-0 items-center gap-1" data-agent>
          <BotIcon className="size-3.5 shrink-0" />
          {link ? (
            <a href={link} target="_blank" rel="noopener noreferrer" className="max-w-64 truncate hover:text-foreground" title={agentLabel}>
              {agentLabel}
            </a>
          ) : (
            <span className="max-w-64 truncate" title={agentLabel}>
              {agentLabel}
            </span>
          )}
        </span>
      )}
      {a.requested_by && a.requested_at && (
        <span className="inline-flex items-center gap-1.5">
          <Avatar name={a.requested_by} className="size-4 text-[8px]" />
          <span className="max-w-40 truncate" title={a.requested_by}>
            {a.requested_by}
          </span>
          <span className="text-faint tabular">· {formatAgo(a.requested_at, now)}</span>
        </span>
      )}
      {a.head_sha && <CommitChip sha={a.head_sha} />}
    </div>
  )
}

function DecisionLine({ a, now }: { a: Approval; now: number }) {
  const d = a.decision
  if (!d) return null
  const ok = d.decision === "approved"
  return (
    <div className={cn("rounded-lg border px-3 py-2.5", ok ? "border-st-passed/30 bg-st-passed/5" : "border-st-failed/30 bg-st-failed/5")} data-decision={d.decision}>
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
        {ok ? <CheckIcon className="size-4 text-st-passed" /> : <MessageSquareIcon className="size-4 text-st-failed" />}
        <span className="font-medium">{ok ? "Approved" : "Changes requested"}</span>
        <span className="text-muted-foreground">by {d.by}</span>
        <span className="text-xs text-faint tabular">· {formatAgo(d.at, now)}</span>
        {d.head_sha && <span className="font-mono text-2xs text-muted-foreground">at {shortSha(d.head_sha)}</span>}
      </div>
      {d.comment && <Markdown source={d.comment} className="mt-1.5 text-sm" />}
      {(d.marks?.length ?? 0) > 0 && <MarksView marks={d.marks!} attachments={a.attachments} marked={d.marked} className="mt-2.5" />}
    </div>
  )
}

/** The previous round's decision, next to the new evidence: its comment and its marks on the old
 * screenshots, so the person checks they were addressed. */
function PreviousRound({ a }: { a: Approval }) {
  const full = useQuery({ ...q.approval(a.project, a.subject), enabled: a.round > 1 && !a.history })
  const src = a.history ? a : full.data
  const prev = src?.history?.findLast((e) => e.kind === "decided" && e.round === a.round - 1)
  const [open, setOpen] = React.useState(true)
  if (!prev || (!prev.comment && !prev.marks?.length)) return null
  const n = prev.marks?.length ?? 0
  const earlier: Attachment[] = src?.earlier ?? []
  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <section className="rounded-lg border border-dashed px-3 py-2" data-previous-round={prev.round}>
        <CollapsibleTrigger className="group flex w-full items-center gap-1.5 text-left text-xs text-muted-foreground hover:text-foreground" data-previous-toggle>
          <HistoryIcon className="size-3.5" />
          <span className="font-medium text-foreground">
            Previous round{n > 0 ? `: ${n} ${n === 1 ? "comment" : "comments"}` : ""}
          </span>
          <span className="truncate">
            · {prev.decision === "approved" ? "approved" : "changes requested"} by {prev.by}
          </span>
          <ChevronDownIcon className="ml-auto size-3.5 shrink-0 transition-transform group-data-[state=open]:rotate-180" />
        </CollapsibleTrigger>
        <CollapsibleContent>
          {prev.comment && <Markdown source={prev.comment} className="mt-2 border-l-2 pl-2.5 text-sm text-foreground/85" />}
          {n > 0 && <MarksView marks={prev.marks!} attachments={earlier} marked={prev.marked} className="mt-2.5 pb-1" />}
        </CollapsibleContent>
      </section>
    </Collapsible>
  )
}

/** The marks a decider draws before deciding, and the screenshot open in the viewer. */
function useDraftMarks() {
  const [marks, setMarks] = React.useState<DraftMark[]>([])
  const [view, setView] = React.useState<View | null>(null)
  const seq = React.useRef(0)
  return {
    marks,
    view,
    setView,
    add: (m: Omit<DraftMark, "id">) => {
      const id = `m${++seq.current}`
      setMarks((ms) => [...ms, { ...m, id }])
      return id
    },
    change: (id: string, text: string) => setMarks((ms) => ms.map((m) => (m.id === id ? { ...m, text } : m))),
    remove: (id: string) => setMarks((ms) => ms.filter((m) => m.id !== id)),
  }
}

export function ApprovalCard({ a, now, canDecide, canWithdraw }: { a: Approval; now: number; canDecide: boolean; canWithdraw: boolean }) {
  const url = httpUrl(a.url)
  const pending = a.state === "pending"
  const marking = pending && !a.stale && a.pr_state !== "closed" && a.pr_state !== "merged" && canDecide
  const dm = useDraftMarks()
  const images = orderedImages(a.attachments)
  // Marks of screenshots no longer in the round (deleted meanwhile) are dropped: the server would refuse them.
  const marks = numbered(dm.marks.filter((m) => images.some((x) => x.id === m.attachment)))
  return (
    <article
      id={`approval-${a.id}`}
      data-approval={a.subject}
      data-project={a.project}
      data-state={a.state}
      className="scroll-mt-4 border-y bg-card md:rounded-xl md:border"
    >
      <header className="space-y-2 px-4 pt-4 pb-3">
        <div className="flex min-w-0 items-start gap-2.5">
          <div className="min-w-0 flex-1">
            <div className="mb-1 flex items-center gap-2">
              <ApprovalStateBadge a={a} />
              <SubjectRef pr={a.pr} icon />
              <span className="min-w-0 truncate text-2xs text-faint" title={a.project}>
                {a.project}
              </span>
            </div>
            <h2 className="text-[15px] leading-snug font-semibold text-balance wrap-anywhere text-foreground">
              {url ? (
                <a href={url} target="_blank" rel="noopener noreferrer" className="decoration-faint underline-offset-2 hover:underline" data-title>
                  {approvalTitle(a)}
                </a>
              ) : (
                <span data-title>{approvalTitle(a)}</span>
              )}
            </h2>
          </div>
          {pending && canWithdraw && a.request && <Withdraw key={a.request} a={a} request={a.request} />}
          {url && (
            <Button variant="ghost" size="icon-sm" asChild className="shrink-0 text-muted-foreground">
              <a href={url} target="_blank" rel="noopener noreferrer" aria-label={a.pr ? "Open the pull request" : "Open the branch"}>
                <ExternalLinkIcon />
              </a>
            </Button>
          )}
        </div>
        <Meta a={a} now={now} />
        {a.stale && (
          <div role="status" className="flex items-start gap-2 rounded-md border border-st-lost/35 bg-st-lost/8 px-2.5 py-1.5 text-xs" data-stale>
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0 text-st-lost" />
            <span>
              {a.decision ? (
                <>
                  <span className="font-medium">Re-review:</span> new commits since the {a.decision.decision === "approved" ? "approval" : "decision"} at{" "}
                  <span className="font-mono">{shortSha(a.decision.head_sha ?? "")}</span>.
                </>
              ) : (
                <>
                  <span className="font-medium">New commits</span> since the request at <span className="font-mono">{shortSha(a.request_sha ?? "")}</span>: the screenshots may be older than the code.
                </>
              )}
            </span>
          </div>
        )}
      </header>
      <div className="space-y-4 px-4 pb-4">
        {a.summary && <CollapsibleMarkdown source={a.summary} collapsedHeight={132} data-summary />}
        <Evidence
          attachments={a.attachments}
          empty="No screenshots, videos or links attached."
          mark={marking ? { marks, onAdd: dm.add, onChange: dm.change, onDelete: dm.remove, view: dm.view, onView: dm.setView } : undefined}
        >
          {marking && <DraftMarks marks={marks} images={images} onChange={dm.change} onDelete={dm.remove} onOpen={(attachment, mark) => dm.setView({ attachment, mark })} />}
        </Evidence>
        {a.round > 1 && <PreviousRound a={a} />}
        <DecisionLine a={a} now={now} />
        <History a={a} now={now} />
        {marking && <Decide a={a} marks={marks} />}
      </div>
    </article>
  )
}

/** A pending approval in one line, for the lane on the Work page. */
export function ApprovalRow({ a, now }: { a: Approval; now: number }) {
  const first = orderedImages(a.attachments)[0]
  return (
    <Link
      to="/approvals"
      hash={`approval-${a.id}`}
      search={{ project: a.project }}
      data-approval-row={a.subject}
      className="flex min-w-0 items-center gap-3 border-b border-border/60 py-2 pr-4 pl-4 text-sm last:border-0 hover:bg-hover md:pl-5"
    >
      <span className="grid h-9 w-14 shrink-0 place-items-center overflow-hidden rounded-md border bg-subtle">
        {first ? <img src={api.attachmentUrl(first.id)} alt="" loading="lazy" className="size-full object-cover object-top" /> : <GitPullRequestIcon className="size-4 text-faint" />}
      </span>
      <span className="min-w-0 flex-1">
        <span className="flex min-w-0 items-center gap-2">
          <SubjectRef pr={a.pr} icon />
          <span className="min-w-0 truncate font-medium">{approvalTitle(a)}</span>
        </span>
        <span className="mt-0.5 flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
          <span className="truncate">{a.agent?.agent || a.requested_by}</span>
          <span className="shrink-0 text-faint tabular">{a.requested_at ? formatAgo(a.requested_at, now) : ""}</span>
          <span className="shrink-0 text-faint">· {plural(a.attachments.length, "attachment")}</span>
          {a.stale && <span className="shrink-0 text-st-lost">· new commits</span>}
        </span>
      </span>
      <span className="hidden shrink-0 text-xs font-medium text-foreground sm:inline">Review</span>
      <ChevronRightIcon className="size-4 shrink-0 text-faint" />
    </Link>
  )
}
