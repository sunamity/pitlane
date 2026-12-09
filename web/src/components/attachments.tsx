// Attachments: screenshots as a contact sheet with a lightbox, videos and links. Approvals show a
// round's evidence with them, issues their body's and each comment's.
import * as React from "react"
import { Dialog as DialogPrimitive } from "radix-ui"
import { ChevronLeftIcon, ChevronRightIcon, ExternalLinkIcon, SquareDashedMousePointerIcon, XIcon } from "lucide-react"
import { httpUrl } from "@/components/bits"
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

/** Marking the screenshots (a pending approval's decider): how many marks each has, which one is
 * being marked, and opening one to mark it. */
export interface MarkHooks {
  counts: Record<string, number>
  open?: string
  onMark: (a: Attachment) => void
}

function Tile({ a, tags, onOpen, mark }: { a: Attachment; tags: string[]; onOpen: () => void; mark?: MarkHooks }) {
  const count = mark?.counts[a.id] ?? 0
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
      {mark && (
        <button
          type="button"
          onClick={() => mark.onMark(a)}
          aria-pressed={mark.open === a.id}
          data-mark-open={a.id}
          className={cn(
            "mt-1 -ml-1.5 inline-flex h-8 items-center gap-1.5 rounded-md px-1.5 text-xs outline-none hover:bg-hover hover:text-foreground focus-visible:ring-3 focus-visible:ring-ring/50 md:h-7",
            mark.open === a.id ? "bg-muted text-foreground" : count ? "text-foreground" : "text-muted-foreground",
          )}
        >
          <SquareDashedMousePointerIcon className="size-3.5" />
          {count ? plural(count, "mark") : "Mark"}
        </button>
      )}
    </figure>
  )
}

type VariantFilter = "all" | "light" | "dark"

/** Screenshots as a contact sheet: small tiles of one size, as many per row as fit (larger ones
 * when there are only a few), each with its caption. A tap opens the lightbox. With both light and
 * dark screenshots, a filter shows one theme. */
export function Gallery({ images, mark }: { images: Attachment[]; mark?: MarkHooks }) {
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
          <Tile key={a.id} a={a} tags={tags(a)} onOpen={() => setOpen(i)} mark={mark} />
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
            <p className="min-h-5 text-center text-sm wrap-anywhere text-white/80">{a?.caption}</p>
            {images.length > 1 && (
              <div className="mx-auto mt-2 flex max-w-full gap-1.5 overflow-x-auto pb-1 [scrollbar-width:none] sm:justify-center" data-filmstrip data-scroll-x>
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

