// Attachments: screenshots as a contact sheet with a lightbox, videos and links. Approvals show a
// round's evidence with them, issues their body's and each comment's.
import * as React from "react"
import { Dialog as DialogPrimitive } from "radix-ui"
import { ChevronLeftIcon, ChevronRightIcon, ExternalLinkIcon, XIcon } from "lucide-react"
import { httpUrl } from "@/components/bits"
import { MarkBadge, MarkCard, ScreenshotStage, ToolPicker, type Review, type Sel, type Tool } from "@/components/marks"
import * as api from "@/lib/api/client"
import type { Attachment } from "@/lib/api/types"
import { formatBytes, plural } from "@/lib/format"
import { cn } from "@/lib/utils"

const ROLE_ORDER: Record<string, number> = { before: 0, after: 1 }
const VARIANT_ORDER: Record<string, number> = { light: 0, dark: 1 }
const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)

/** Screenshots in the order they were attached, except that befores come before afters and a
 * screen's (caption's) shots stay together, light before dark. */
export function orderedImages(as: Attachment[]): Attachment[] {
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

/** A screenshot open in the viewer, and the mark whose comment is open on it. */
export interface View {
  attachment: string
  mark?: string
}

/** Marking the screenshots (a pending approval's decider), in the viewer: the draft marks, and
 * which screenshot the viewer shows (the card opens it at a mark from its list). */
export interface MarkHooks extends Review {
  view: View | null
  onView: (v: View | null) => void
}

function Tile({ a, tags, onOpen, marks }: { a: Attachment; tags: string[]; onOpen: () => void; marks?: number }) {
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
        {!!marks && (
          <span className="absolute top-1.5 right-1.5 inline-flex items-center gap-1 rounded-full bg-black/70 py-0.5 pr-2 pl-0.5 text-2xs font-medium text-white" data-tile-marks={marks}>
            <MarkBadge n={marks} />
            {marks === 1 ? "mark" : "marks"}
          </span>
        )}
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
 * when there are only a few, two a row on a phone), each with its caption. A tap opens the viewer,
 * where a decider marks them. With both light and dark screenshots, a filter shows one theme. */
export function Gallery({ images, mark }: { images: Attachment[]; mark?: MarkHooks }) {
  const [own, setOwn] = React.useState<View | null>(null)
  const [variant, setVariant] = React.useState<VariantFilter>("all")
  const view = mark ? mark.view : own
  const setView = mark ? mark.onView : setOwn
  if (images.length === 0) return null
  const d = distinct(images)
  const filtered = d.variant && variant !== "all" ? images.filter((a) => !a.variant || a.variant === variant) : images
  // The viewer goes through the screenshots shown; one opened from elsewhere among all of them.
  const shown = view && !filtered.some((a) => a.id === view.attachment) ? images : filtered
  const tags = (a: Attachment) => tagsOf(a, d)
  const counts: Record<string, number> = {}
  for (const m of mark?.marks ?? []) counts[m.attachment] = (counts[m.attachment] ?? 0) + 1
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
                  className={cn("px-2.5 py-1 text-2xs outline-none hover:text-foreground focus-visible:bg-hover md:px-2 md:py-0.5", variant === v ? "bg-muted text-foreground" : "text-muted-foreground")}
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
        className={cn(
          "grid grid-cols-2 gap-x-3 gap-y-4",
          images.length > 3 ? "sm:grid-cols-[repeat(auto-fill,minmax(8rem,1fr))]" : "sm:grid-cols-[repeat(auto-fill,minmax(14rem,1fr))]",
          images.length === 1 && "grid-cols-1",
        )}
      >
        {filtered.map((a) => (
          <Tile key={a.id} a={a} tags={tags(a)} onOpen={() => setView({ attachment: a.id })} marks={mark ? (counts[a.id] ?? 0) : undefined} />
        ))}
      </div>
      <Viewer images={shown} tags={tags} view={view} onView={setView} review={mark} counts={counts} />
    </section>
  )
}

/** Whether the window is at least sm (640px) wide. */
function useWide() {
  const query = "(min-width: 640px)"
  const [wide, setWide] = React.useState(() => typeof window === "undefined" || window.matchMedia(query).matches)
  React.useEffect(() => {
    const mq = window.matchMedia(query)
    const update = () => setWide(mq.matches)
    update()
    mq.addEventListener("change", update)
    return () => mq.removeEventListener("change", update)
  }, [])
  return wide
}

/** The screenshot viewer, full screen: one screenshot as large as fits; arrows, ← → keys, swipes
 * beside it and the filmstrip move between them; Esc closes. With review, a decider marks it right
 * there: with Box or Arrow picked, a drag on it draws one, whose comment opens beside it (docked at the bottom
 * on a phone); a tap on a mark opens its comment again. */
function Viewer({
  images,
  tags,
  view,
  onView,
  review,
  counts,
}: {
  images: Attachment[]
  tags: (a: Attachment) => string[]
  view: View | null
  onView: (v: View | null) => void
  review?: Review
  counts: Record<string, number>
}) {
  const index = view ? images.findIndex((x) => x.id === view.attachment) : -1
  const a = index >= 0 ? images[index] : undefined
  // No tool at first: a finger on the screenshot zooms and looks; marking starts with a tool.
  const [tool, setTool] = React.useState<Tool | null>(null)
  const [sel, setSel] = React.useState<Sel | null>(null)
  const wide = useWide()
  const touch = React.useRef<{ x: number; y: number } | null>(null)
  const marks = review?.marks ?? []
  const selMark = sel ? marks.find((m) => m.id === sel.id) : undefined

  // Opened at a mark (from the card's list): its comment, open.
  const wanted = view?.mark
  React.useEffect(() => {
    if (!wanted) return
    const m = marks.find((x) => x.id === wanted)
    setSel(m ? { id: m.id, fresh: false, text: m.text ?? "" } : null)
    // Only when asked for: not again as the marks change.
  }, [wanted])
  // A mark deleted elsewhere closes its comment.
  if (sel && !selMark) setSel(null)

  /** Keeps the open comment as typed (a fresh mark left without one goes) and closes it. */
  const commit = () => {
    if (!sel || !review) return setSel(null)
    if (sel.fresh && !sel.text.trim()) review.onDelete(sel.id)
    else review.onChange(sel.id, sel.text.trim())
    setSel(null)
  }
  /** Closes the open comment unchanged; a fresh mark goes with it. */
  const cancel = () => {
    if (sel?.fresh) review?.onDelete(sel.id)
    setSel(null)
  }
  const go = (d: number) => {
    if (index < 0 || images.length < 2) return
    commit()
    onView({ attachment: images[(index + d + images.length) % images.length]!.id })
  }
  const close = () => {
    commit()
    setTool(null)
    onView(null)
  }
  const select = (s: Sel | null) => {
    if (sel && s?.id === sel.id) return // already open, as typed
    if (sel) commit()
    setSel(s)
  }

  // The neighbours load ahead, so moving to them shows them at once.
  React.useEffect(() => {
    if (index < 0 || images.length < 2) return
    for (const d of [1, -1]) new Image().src = api.attachmentUrl(images[(index + d + images.length) % images.length]!.id)
  }, [index, images])

  const card =
    sel && selMark ? (
      <MarkCard
        n={selMark.n}
        sel={sel}
        onText={(text) => setSel((s) => (s ? { ...s, text } : s))}
        onSave={commit}
        onCancel={cancel}
        onDelete={() => {
          review?.onDelete(sel.id)
          setSel(null)
        }}
        className={wide ? undefined : "rounded-b-none border-x-0 border-b-0"}
      />
    ) : null
  const here = a ? (counts[a.id] ?? 0) : 0
  return (
    <DialogPrimitive.Root open={!!a} onOpenChange={(o) => !o && close()}>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="fixed inset-0 z-50 bg-black/60" />
        <DialogPrimitive.Content
          data-lightbox
          data-reviewing={review ? "" : undefined}
          className="fixed inset-0 z-50 flex h-dvh flex-col bg-zinc-950 text-white outline-none"
          onEscapeKeyDown={(e) => {
            if (sel) {
              e.preventDefault()
              cancel()
            }
          }}
          onKeyDown={(e) => {
            if ((e.target as HTMLElement).closest("textarea, input")) return
            if (e.key === "ArrowRight") go(1)
            if (e.key === "ArrowLeft") go(-1)
          }}
          onTouchStart={(e) => {
            // Swipes move between screenshots, except while drawing, on a zoomed one, or on a comment.
            const inside = (e.target as HTMLElement).closest("[data-mark-surface][data-drawing], [data-mark-surface][data-zoomed], [data-mark-editor], [data-mark-label]")
            touch.current = inside ? null : { x: e.touches[0]!.clientX, y: e.touches[0]!.clientY }
          }}
          onTouchEnd={(e) => {
            const t = touch.current
            touch.current = null
            if (!t) return
            const dx = e.changedTouches[0]!.clientX - t.x
            const dy = e.changedTouches[0]!.clientY - t.y
            if (Math.abs(dx) > 40 && Math.abs(dx) > Math.abs(dy)) go(dx < 0 ? 1 : -1)
            else if (dy > 80 && Math.abs(dy) > Math.abs(dx) && !sel) close()
          }}
        >
          <DialogPrimitive.Title className="sr-only">{a?.caption || "Screenshot"}</DialogPrimitive.Title>
          <DialogPrimitive.Description className="sr-only">
            Screenshot {index + 1} of {images.length}. Use the arrow keys or swipe to move between screenshots.
            {review ? " Pick Box or Arrow, then drag on the screenshot to mark a spot and comment on it." : ""}
          </DialogPrimitive.Description>
          <div className="flex h-14 shrink-0 items-center gap-2 pr-2 pl-3 text-sm sm:gap-3 sm:pr-3 md:h-12">
            <span className="shrink-0 tabular text-white/70" data-lightbox-count>
              {index + 1} / {images.length}
            </span>
            {a && <span className="min-w-0 flex-1 truncate font-medium">{[a.caption, ...tags(a)].filter(Boolean).join(" · ")}</span>}
            <span className="ml-auto flex shrink-0 items-center gap-1">
              {review && <ToolPicker tool={tool} onTool={setTool} />}
              {a && (
                <a href={api.attachmentUrl(a.id)} target="_blank" rel="noreferrer" className="hidden rounded-md px-2 py-1 text-xs text-white/70 hover:bg-white/10 hover:text-white sm:block">
                  Original
                </a>
              )}
              <DialogPrimitive.Close className="grid size-10 place-items-center rounded-md text-white/80 hover:bg-white/10 hover:text-white md:size-9" aria-label="Close" data-viewer-close>
                <XIcon className="size-5" />
              </DialogPrimitive.Close>
            </span>
          </div>
          <div className="relative flex min-h-0 flex-1 px-2 sm:px-16">
            {a && (
              <ScreenshotStage
                key={a.id}
                a={a}
                review={review}
                tool={tool}
                sel={sel}
                onSel={select}
                card={wide ? card : undefined}
                onBack={() => (sel ? commit() : close())}
              />
            )}
            {images.length > 1 && (
              <>
                <button type="button" onClick={() => go(-1)} aria-label="Previous" className="absolute top-1/2 left-3 hidden size-10 -translate-y-1/2 place-items-center rounded-full bg-white/10 hover:bg-white/20 sm:grid">
                  <ChevronLeftIcon className="size-5" />
                </button>
                <button type="button" onClick={() => go(1)} aria-label="Next" className="absolute top-1/2 right-3 hidden size-10 -translate-y-1/2 place-items-center rounded-full bg-white/10 hover:bg-white/20 sm:grid">
                  <ChevronRightIcon className="size-5" />
                </button>
              </>
            )}
          </div>
          {card && !wide ? (
            <div className="shrink-0 pb-[env(safe-area-inset-bottom)]">{card}</div>
          ) : (
            <div className="shrink-0 px-4 pt-2 pb-[max(env(safe-area-inset-bottom),12px)]">
              <p className="min-h-5 text-center text-xs text-white/60" data-viewer-hint>
                {review
                  ? here
                    ? `${plural(here, "mark")} on this one. Tap a number to change its comment${tool ? ", or drag to add another." : ", or pick Box or Arrow to add another."}`
                    : tool
                      ? "Drag on the screenshot to mark a spot, or tap it. Each mark gets your comment for the agent."
                      : "Pick Box or Arrow to mark a spot for the agent. Two fingers zoom."
                  : null}
              </p>
              {images.length > 1 && (
                <div className="mx-auto mt-2 flex max-w-full gap-1.5 overflow-x-auto pb-1 [scrollbar-width:none] sm:justify-center" data-filmstrip data-scroll-x>
                  {images.map((x, i) => (
                    <button
                      key={x.id}
                      type="button"
                      ref={i === index ? (el) => el?.scrollIntoView({ block: "nearest", inline: "nearest" }) : undefined}
                      onClick={() => i !== index && go(i - index)}
                      aria-label={`Screenshot ${i + 1}${x.caption ? `: ${x.caption}` : ""}${counts[x.id] ? `, ${plural(counts[x.id]!, "mark")}` : ""}`}
                      aria-current={i === index || undefined}
                      className={cn(
                        "relative h-11 w-16 shrink-0 overflow-hidden rounded border border-white/10 outline-none focus-visible:ring-2 focus-visible:ring-white/60 md:h-10",
                        i === index ? "opacity-100 ring-2 ring-white" : "opacity-50 hover:opacity-80",
                      )}
                    >
                      <img src={api.attachmentUrl(x.id)} alt="" loading="lazy" className="size-full object-cover object-top" />
                      {!!counts[x.id] && <MarkBadge n={counts[x.id]!} className="absolute top-0.5 right-0.5 h-4 min-w-4 text-[10px]" />}
                    </button>
                  ))}
                </div>
              )}
            </div>
          )}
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

/** Attachments shown together: an approval round's evidence, an issue body's or a comment's
 * screenshots, videos and links. `empty` is said when there are none (nothing by default). */
export function Evidence({ attachments, empty, className, mark, children }: { attachments: Attachment[]; empty?: string; className?: string; mark?: MarkHooks; children?: React.ReactNode }) {
  const images = orderedImages(attachments)
  const videos = attachments.filter((a) => a.kind === "video" && !a.url)
  const links = attachments.filter((a) => !!a.url)
  if (attachments.length === 0) return empty ? <p className="text-sm text-muted-foreground">{empty}</p> : null
  return (
    <div className={cn("space-y-4", className)}>
      <Gallery images={images} mark={mark} />
      {children}
      {videos.length > 0 && <Videos videos={videos} />}
      {links.length > 0 && <Links links={links} />}
    </div>
  )
}

