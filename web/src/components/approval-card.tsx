import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Dialog as DialogPrimitive } from "radix-ui"
import {
  BotIcon,
  CheckIcon,
  ChevronDownIcon,
  ChevronLeftIcon,
  ChevronRightIcon,
  ExternalLinkIcon,
  GitBranchIcon,
  GitPullRequestIcon,
  HistoryIcon,
  MessageSquareIcon,
  TriangleAlertIcon,
  XIcon,
} from "lucide-react"
import { toast } from "sonner"
import { Avatar, CommitChip, httpUrl, SubjectRef } from "@/components/bits"
import { CollapsibleMarkdown, Markdown } from "@/components/markdown"
import { Button } from "@/components/ui/button"
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible"
import { Textarea } from "@/components/ui/textarea"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import { ApiError } from "@/lib/api/http"
import type { Approval, ApprovalEntry, Attachment } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatBytes, formatDateTime, plural, shortSha } from "@/lib/format"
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
      {s.label}
    </span>
  )
}

const approvalTitle = (a: Approval) => a.title || a.branch || a.subject

// ---- the gallery ----

const ROLE_ORDER: Record<string, number> = { before: 0, after: 1 }
const VARIANT_ORDER: Record<string, number> = { light: 0, dark: 1 }
const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)

/** Screenshots in the order they were attached, except that befores come before afters and a
 * screen's (caption's) shots stay together, light before dark. */
function orderedImages(as: Attachment[]): Attachment[] {
  const images = as.filter((a) => a.kind === "image" && !a.url)
  const firstOf = new Map<string, number>()
  images.forEach((a, i) => firstOf.has(a.caption ?? "") || firstOf.set(a.caption ?? "", i))
  return images
    .map((a, i) => ({ a, i }))
    .sort(
      (x, y) =>
        (ROLE_ORDER[x.a.role ?? ""] ?? 2) - (ROLE_ORDER[y.a.role ?? ""] ?? 2) ||
        firstOf.get(x.a.caption ?? "")! - firstOf.get(y.a.caption ?? "")! ||
        (VARIANT_ORDER[x.a.variant ?? ""] ?? 2) - (VARIANT_ORDER[y.a.variant ?? ""] ?? 2) ||
        x.i - y.i,
    )
    .map(({ a }) => a)
}

/** Which tags tell a round's screenshots apart: a role only when there is both a before and an
 * after, a variant only when there is both a light and a dark. A lone "After" or "Light" says
 * nothing, so it is not shown. */
type Distinct = { role: boolean; variant: boolean }

function distinct(images: Attachment[]): Distinct {
  const has = (k: "role" | "variant", v: string) => images.some((a) => a[k] === v)
  return { role: has("role", "before") && has("role", "after"), variant: has("variant", "light") && has("variant", "dark") }
}

const tagsOf = (a: Attachment, d: Distinct) => [d.role ? a.role : "", d.variant ? a.variant : ""].filter(Boolean).map((t) => cap(t!))

function Tile({ a, tags, onOpen }: { a: Attachment; tags: string[]; onOpen: () => void }) {
  const [loaded, setLoaded] = React.useState(false)
  return (
    <figure className="min-w-0" data-attachment={a.id} data-variant={a.variant} data-role={a.role}>
      <button
        type="button"
        onClick={onOpen}
        aria-label={`Enlarge ${[...tags, a.caption].filter(Boolean).join(" · ") || "screenshot"}`}
        className={cn(
          "group relative block aspect-[16/10] w-full overflow-hidden rounded-md border bg-subtle outline-none focus-visible:ring-3 focus-visible:ring-ring/50",
          a.variant === "dark" && "bg-[oklch(0.17_0.004_286)]",
          a.variant === "light" && "bg-[oklch(0.985_0.001_286)]",
        )}
      >
        {!loaded && <span className="absolute inset-0 animate-pulse bg-muted/50" />}
        <img
          src={api.attachmentUrl(a.id)}
          alt={a.caption || tags.join(" ") || "Screenshot"}
          loading="lazy"
          decoding="async"
          onLoad={() => setLoaded(true)}
          className="relative size-full object-cover object-top transition-opacity group-hover:opacity-90"
        />
      </button>
      {(a.caption || tags.length > 0) && (
        <figcaption className="mt-1.5 min-w-0 text-xs leading-snug">
          {a.caption && (
            <span className="line-clamp-2 text-foreground/85" title={a.caption}>
              {a.caption}
            </span>
          )}
          {tags.length > 0 && (
            <span className="mt-0.5 block text-2xs text-muted-foreground" data-tags>
              {tags.join(" · ")}
            </span>
          )}
        </figcaption>
      )}
    </figure>
  )
}

type VariantFilter = "all" | "light" | "dark"

/** Screenshots as a contact sheet: small tiles of one size, as many per row as fit (larger ones
 * when there are only a few), each with its caption. A tap opens the lightbox. With both light and
 * dark screenshots, a filter shows one theme. */
function Gallery({ images }: { images: Attachment[] }) {
  const [open, setOpen] = React.useState<number | null>(null)
  const [variant, setVariant] = React.useState<VariantFilter>("all")
  if (images.length === 0) return null
  const d = distinct(images)
  const shown = d.variant && variant !== "all" ? images.filter((a) => !a.variant || a.variant === variant) : images
  const tags = (a: Attachment) => tagsOf(a, d)
  return (
    <section>
      {(images.length > 3 || d.variant) && (
        <div className="mb-2 flex min-h-6 items-center gap-2 text-xs text-muted-foreground">
          <span className="tabular" data-gallery-count>
            {plural(images.length, "screenshot")}
          </span>
          {d.variant && (
            <span className="ml-auto inline-flex overflow-hidden rounded-md border" role="group" aria-label="Theme" data-variant-filter>
              {(["all", "light", "dark"] as const).map((v) => (
                <button
                  key={v}
                  type="button"
                  aria-pressed={variant === v}
                  onClick={() => setVariant(v)}
                  className={cn("px-2 py-0.5 text-2xs outline-none hover:text-foreground focus-visible:bg-hover", variant === v ? "bg-muted text-foreground" : "text-muted-foreground")}
                >
                  {v === "all" ? "Both" : cap(v)}
                </button>
              ))}
            </span>
          )}
        </div>
      )}
      <div
        data-gallery
        className={cn("grid gap-x-3 gap-y-4", images.length > 3 ? "grid-cols-[repeat(auto-fill,minmax(8rem,1fr))]" : "grid-cols-[repeat(auto-fill,minmax(14rem,1fr))]")}
      >
        {shown.map((a, i) => (
          <Tile key={a.id} a={a} tags={tags(a)} onOpen={() => setOpen(i)} />
        ))}
      </div>
      <Lightbox images={shown} tags={tags} index={open} onIndex={setOpen} />
    </section>
  )
}

/** Full-screen view of one screenshot: arrows, ← → keys and swipes move between them, Esc closes. */
function Lightbox({ images, tags, index, onIndex }: { images: Attachment[]; tags: (a: Attachment) => string[]; index: number | null; onIndex: (i: number | null) => void }) {
  const a = index === null ? undefined : images[index]
  const go = React.useCallback((d: number) => index !== null && onIndex((index + d + images.length) % images.length), [index, images.length, onIndex])
  const touch = React.useRef<{ x: number; y: number } | null>(null)
  return (
    <DialogPrimitive.Root open={!!a} onOpenChange={(o) => !o && onIndex(null)}>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="fixed inset-0 z-50 bg-black/60" />
        <DialogPrimitive.Content
          data-lightbox
          className="fixed inset-0 z-50 flex flex-col bg-zinc-950 text-white outline-none"
          onKeyDown={(e) => {
            if (e.key === "ArrowRight") go(1)
            if (e.key === "ArrowLeft") go(-1)
          }}
          onTouchStart={(e) => (touch.current = { x: e.touches[0]!.clientX, y: e.touches[0]!.clientY })}
          onTouchEnd={(e) => {
            const t = touch.current
            touch.current = null
            if (!t) return
            const dx = e.changedTouches[0]!.clientX - t.x
            const dy = e.changedTouches[0]!.clientY - t.y
            if (Math.abs(dx) > 40 && Math.abs(dx) > Math.abs(dy)) go(dx < 0 ? 1 : -1)
            else if (dy > 80 && Math.abs(dy) > Math.abs(dx)) onIndex(null)
          }}
        >
          <DialogPrimitive.Title className="sr-only">{a?.caption || "Screenshot"}</DialogPrimitive.Title>
          <DialogPrimitive.Description className="sr-only">
            Screenshot {index !== null ? index + 1 : 0} of {images.length}. Use the arrow keys or swipe to move between screenshots.
          </DialogPrimitive.Description>
          <div className="flex h-12 shrink-0 items-center gap-3 px-3 text-sm">
            <span className="tabular text-white/70" data-lightbox-count>
              {index !== null ? index + 1 : 0} / {images.length}
            </span>
            {a && <span className="min-w-0 truncate font-medium">{tags(a).join(" · ")}</span>}
            <span className="ml-auto flex items-center gap-1">
              {a && (
                <a href={api.attachmentUrl(a.id)} target="_blank" rel="noreferrer" className="rounded-md px-2 py-1 text-xs text-white/70 hover:bg-white/10 hover:text-white">
                  Original
                </a>
              )}
              <DialogPrimitive.Close className="grid size-9 place-items-center rounded-md text-white/80 hover:bg-white/10 hover:text-white" aria-label="Close">
                <XIcon className="size-5" />
              </DialogPrimitive.Close>
            </span>
          </div>
          <div className="relative flex min-h-0 flex-1 items-center justify-center px-2 sm:px-16" onClick={(e) => e.target === e.currentTarget && onIndex(null)}>
            {a && <img key={a.id} src={api.attachmentUrl(a.id)} alt={a.caption || "Screenshot"} className="max-h-full max-w-full rounded-md object-contain shadow-2xl" />}
            {images.length > 1 && (
              <>
                <button type="button" onClick={() => go(-1)} aria-label="Previous" className="absolute left-3 hidden size-10 place-items-center rounded-full bg-white/10 hover:bg-white/20 sm:grid">
                  <ChevronLeftIcon className="size-5" />
                </button>
                <button type="button" onClick={() => go(1)} aria-label="Next" className="absolute right-3 hidden size-10 place-items-center rounded-full bg-white/10 hover:bg-white/20 sm:grid">
                  <ChevronRightIcon className="size-5" />
                </button>
              </>
            )}
          </div>
          <div className="shrink-0 px-4 pt-2 pb-[max(env(safe-area-inset-bottom),12px)]">
            <p className="min-h-5 text-center text-sm text-white/80">{a?.caption}</p>
            {images.length > 1 && (
              <div className="mx-auto mt-2 flex max-w-full gap-1.5 overflow-x-auto pb-1 [scrollbar-width:none] sm:justify-center" data-filmstrip>
                {images.map((x, i) => (
                  <button
                    key={x.id}
                    type="button"
                    ref={i === index ? (el) => el?.scrollIntoView({ block: "nearest", inline: "nearest" }) : undefined}
                    onClick={() => onIndex(i)}
                    aria-label={`Screenshot ${i + 1}${x.caption ? `: ${x.caption}` : ""}`}
                    aria-current={i === index || undefined}
                    className={cn(
                      "h-10 w-16 shrink-0 overflow-hidden rounded border border-white/10 outline-none focus-visible:ring-2 focus-visible:ring-white/60",
                      i === index ? "opacity-100 ring-2 ring-white" : "opacity-50 hover:opacity-80",
                    )}
                  >
                    <img src={api.attachmentUrl(x.id)} alt="" loading="lazy" className="size-full object-cover object-top" />
                  </button>
                ))}
              </div>
            )}
          </div>
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  )
}

function Videos({ videos }: { videos: Attachment[] }) {
  return (
    <div className="grid gap-3 md:grid-cols-2">
      {videos.map((v) => (
        <figure key={v.id} className="min-w-0" data-attachment={v.id}>
          <video controls playsInline preload="metadata" src={api.attachmentUrl(v.id)} className="aspect-video w-full rounded-lg border bg-black" />
          <figcaption className="mt-1.5 flex items-baseline gap-2 text-xs text-muted-foreground">
            <span className="min-w-0 truncate">{v.caption || "Video"}</span>
            {v.size ? <span className="ml-auto shrink-0 tabular text-faint">{formatBytes(v.size)}</span> : null}
          </figcaption>
        </figure>
      ))}
    </div>
  )
}

/** Links: previews, and screenshots or videos hosted elsewhere (never loaded inline). */
function Links({ links }: { links: Attachment[] }) {
  return (
    <ul className="divide-y divide-border/60 rounded-lg border">
      {links.map((l) => {
        const href = httpUrl(l.url)
        let host = l.url ?? ""
        try {
          const u = new URL(l.url ?? "")
          host = u.host + (u.pathname === "/" ? "" : u.pathname)
        } catch {
          /* shown as given */
        }
        return (
          <li key={l.id} data-attachment={l.id} data-preview={l.kind === "preview" || undefined}>
            <a href={href} target="_blank" rel="noopener noreferrer nofollow" className="flex min-h-11 items-center gap-3 px-3 py-2 text-sm hover:bg-hover">
              <ExternalLinkIcon className="size-4 shrink-0 text-muted-foreground" />
              <span className="min-w-0 flex-1">
                <span className="block truncate font-medium text-foreground">{l.caption || (l.kind === "preview" ? "Preview" : `External ${l.kind}`)}</span>
                <span className="block truncate font-mono text-2xs text-muted-foreground">{host}</span>
              </span>
              <span className="shrink-0 text-2xs text-faint">{l.kind === "preview" ? "Open preview" : "Open"}</span>
            </a>
          </li>
        )
      })}
    </ul>
  )
}

/** The evidence of a round: screenshots, videos and links. */
function Evidence({ attachments }: { attachments: Attachment[] }) {
  const images = orderedImages(attachments)
  const videos = attachments.filter((a) => a.kind === "video" && !a.url)
  const links = attachments.filter((a) => !!a.url)
  if (attachments.length === 0) return <p className="text-sm text-muted-foreground">No screenshots, videos or links attached.</p>
  return (
    <div className="space-y-4">
      <Gallery images={images} />
      {videos.length > 0 && <Videos videos={videos} />}
      {links.length > 0 && <Links links={links} />}
    </div>
  )
}

// ---- deciding ----

function Decide({ a }: { a: Approval }) {
  const qc = useQueryClient()
  const [mode, setMode] = React.useState<"idle" | "changes">("idle")
  const [comment, setComment] = React.useState("")
  const ref = React.useRef<HTMLTextAreaElement>(null)
  const what = a.pr ? `#${a.pr}` : approvalTitle(a)
  const m = useMutation({
    mutationFn: (decision: "approved" | "changes_requested") => api.approvalsDecide(a.project, a.subject, { decision, comment: comment.trim() || undefined, request: a.request ?? 0, evidence: a.evidence, head_sha: a.head_sha }),
    onSuccess: (r) => {
      // Off the pending list at once; the approval.decided event refreshes the rest.
      qc.setQueryData<Approval[]>(q.approvals().queryKey, (old) => old?.filter((x) => x.id !== r.id))
      toast(r.state === "approved" ? `Approved ${what}` : `Asked for changes on ${what}`, {
        description: r.state === "approved" ? "The agent's wait ends with approval." : "The agent reads your comment.",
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
      {mode === "changes" && (
        <div className="mb-2.5 space-y-1.5">
          <Textarea
            ref={ref}
            value={comment}
            onChange={(e) => setComment(e.target.value)}
            maxLength={8192}
            rows={3}
            placeholder="What should change? The agent reads this."
            aria-label="What should change"
            onKeyDown={(e) => {
              if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && comment.trim()) m.mutate("changes_requested")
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
            <Button variant="destructive" className="h-10 md:h-8" disabled={!comment.trim() || m.isPending} onClick={() => m.mutate("changes_requested")} data-send-changes>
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

// ---- history ----

function Entry({ e, now }: { e: ApprovalEntry; now: number }) {
  const verb = e.kind === "requested" ? (e.source === "label" ? "labelled for approval" : "asked for approval") : e.decision === "approved" ? "approved" : "requested changes"
  return (
    <li className="relative pb-3 pl-5 last:pb-0" data-entry={e.seq}>
      <span className={cn("absolute top-1.5 left-0 size-2 rounded-full ring-2 ring-background", e.kind === "requested" ? "bg-st-queued" : e.decision === "approved" ? "bg-st-passed" : "bg-st-failed")} />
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
      {e.comment && <Markdown source={e.comment} className="mt-1 border-l-2 pl-2.5 text-xs leading-5 text-foreground/80" />}
    </li>
  )
}

/** Every request and decision, newest first; read when opened (lists carry no history). */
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
            <a href={link} target="_blank" rel="noopener noreferrer" className="max-w-64 truncate hover:text-foreground">
              {agentLabel}
            </a>
          ) : (
            <span className="max-w-64 truncate">{agentLabel}</span>
          )}
        </span>
      )}
      {a.requested_by && a.requested_at && (
        <span className="inline-flex items-center gap-1.5">
          <Avatar name={a.requested_by} className="size-4 text-[8px]" />
          <span className="max-w-40 truncate">{a.requested_by}</span>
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
    </div>
  )
}

export function ApprovalCard({ a, now, canDecide }: { a: Approval; now: number; canDecide: boolean }) {
  const url = httpUrl(a.url)
  const pending = a.state === "pending"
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
              <span className="truncate text-2xs text-faint">{a.project}</span>
            </div>
            <h2 className="text-[15px] leading-snug font-semibold text-balance text-foreground">
              {url ? (
                <a href={url} target="_blank" rel="noopener noreferrer" className="decoration-faint underline-offset-2 hover:underline" data-title>
                  {approvalTitle(a)}
                </a>
              ) : (
                <span data-title>{approvalTitle(a)}</span>
              )}
            </h2>
          </div>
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
        <Evidence attachments={a.attachments} />
        <DecisionLine a={a} now={now} />
        <History a={a} now={now} />
        {pending && canDecide && <Decide a={a} />}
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
