// Marks: a person's comments on spots of an approval's screenshots. Drawn on the screenshot itself
// in the screenshot viewer (a box, or an arrow) with the mouse or a finger, numbered on it, each
// with its comment beside it; sent with the decision, which the server draws on a copy of the
// screenshot for the agent. Coordinates are fractions (0 to 1) of the screenshot's size.
import * as React from "react"
import { ArrowUpRightIcon, CheckIcon, ImageIcon, PencilIcon, SquareDashedMousePointerIcon, SquareIcon, Trash2Icon } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Textarea } from "@/components/ui/textarea"
import * as api from "@/lib/api/client"
import type { ApprovalMark, Attachment, MarkedImage } from "@/lib/api/types"
import { clamp01, shapeOf } from "@/lib/mark-shape"
import { plural } from "@/lib/format"
import { cn } from "@/lib/utils"

/** A mark being drawn, before the decision is sent: its id is the page's own. */
export interface DraftMark extends api.NewMark {
  id: string
}

/** Something drawn on a screenshot, with its number. */
type Shape = Pick<ApprovalMark, "n" | "shape" | "x" | "y" | "w" | "h" | "points">

/** The color of marks, as the server draws them (internal/markimg): between a white and a black
 * edge, so it reads on light and dark screenshots. */
const CORE = "#ff1f6b"

const MARK_TEXT_MAX = 2000

/** The screenshot's name as the server gives it (api.ScreenshotName). */
export function screenshotName(a: Attachment): string {
  const tags = [a.role, a.variant].filter(Boolean)
  return `${a.caption?.trim() ? `“${a.caption.trim()}”` : "Screenshot"}${tags.length ? ` (${tags.join(", ")})` : ""}`
}

/** Numbers draft marks 1, 2, … in the order they were drawn, as the server will. */
export function numbered(marks: DraftMark[]): (DraftMark & { n: number })[] {
  return marks.map((m, i) => ({ ...m, n: i + 1 }))
}

/** The pixel size of an element, kept up to date. */
function useSize(ref: React.RefObject<HTMLElement | null>) {
  const [size, setSize] = React.useState({ w: 0, h: 0 })
  React.useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const update = () => setSize({ w: el.clientWidth, h: el.clientHeight })
    update()
    const ro = new ResizeObserver(update)
    ro.observe(el)
    return () => ro.disconnect()
  }, [ref])
  return size
}

/** One shape drawn in pixels of a w×h box: a black, a white and the core stroke. */
function ShapeSvg({ m, w, h, active }: { m: Shape; w: number; h: number; active?: boolean }) {
  const core = active ? 3.5 : 2.5
  const layers = [
    { color: "#000", width: core + 3, opacity: 0.55 },
    { color: "#fff", width: core + 1.5, opacity: 0.95 },
    { color: CORE, width: core, opacity: 1 },
  ]
  if (m.shape === "arrow" && m.points?.length === 2) {
    const [[x0, y0], [x1, y1]] = m.points.map(([x, y]) => [x * w, y * h]) as [[number, number], [number, number]]
    const ang = Math.atan2(y1 - y0, x1 - x0)
    const len = Math.min(16, Math.hypot(x1 - x0, y1 - y0) / 2)
    const wing = (d: number) => `${x1 - len * Math.cos(ang + d)},${y1 - len * Math.sin(ang + d)}`
    const d = `M${x0},${y0} L${x1},${y1} M${wing(-0.5)} L${x1},${y1} L${wing(0.5)}`
    return (
      <g data-shape="arrow">
        {layers.map((l) => (
          <path key={l.color} d={d} fill="none" stroke={l.color} strokeOpacity={l.opacity} strokeWidth={l.width} strokeLinecap="round" strokeLinejoin="round" />
        ))}
      </g>
    )
  }
  return (
    <g data-shape="rect">
      {layers.map((l) => (
        <rect key={l.color} x={m.x * w} y={m.y * h} width={m.w * w} height={m.h * h} rx={2} fill="none" stroke={l.color} strokeOpacity={l.opacity} strokeWidth={l.width} />
      ))}
    </g>
  )
}

/** A mark's number, as on the screenshot and in the list. */
export function MarkBadge({ n, className }: { n: number; className?: string }) {
  return (
    <span
      className={cn("inline-grid h-5 min-w-5 shrink-0 place-items-center rounded-full px-1 text-[11px] leading-none font-semibold text-white tabular ring-1 ring-black/50", className)}
      style={{ backgroundColor: CORE }}
    >
      {n}
    </span>
  )
}

/** The numbers of marks on the screenshot: above a box's top left corner (inside it at the top
 * edge), at an arrow's tail. */
function Labels({ marks }: { marks: Shape[] }) {
  return marks.map((m) => {
    const arrow = m.shape === "arrow" && m.points?.length === 2
    const [x, y] = arrow ? m.points![0]! : [m.x, m.y]
    const top = y < 0.08
    return (
      <span
        key={m.n}
        data-mark-label={m.n}
        className={cn("pointer-events-none absolute", arrow ? "-translate-x-1/2 -translate-y-1/2" : top ? "translate-x-0.5 translate-y-0.5" : "-translate-x-0.5 -translate-y-[calc(100%+3px)]")}
        style={{ left: `${x * 100}%`, top: `${y * 100}%` }}
      >
        <MarkBadge n={m.n} className="shadow-sm" />
      </span>
    )
  })
}

/** A screenshot at its own aspect, as wide as its box, with marks drawn over it (read only). */
function Shot({ a, marks }: { a: Attachment; marks: Shape[] }) {
  const ref = React.useRef<HTMLDivElement>(null)
  const { w, h } = useSize(ref)
  return (
    <div
      ref={ref}
      data-shot
      className={cn(
        "relative overflow-hidden rounded-md border bg-subtle select-none",
        a.variant === "dark" && "bg-[oklch(0.17_0.004_286)]",
        a.variant === "light" && "bg-[oklch(0.985_0.001_286)]",
      )}
    >
      <img src={api.attachmentUrl(a.id)} alt={a.caption || "Screenshot"} draggable={false} loading="lazy" decoding="async" className="block h-auto w-full" />
      {w > 0 && (
        <svg className="pointer-events-none absolute inset-0 size-full overflow-visible" viewBox={`0 0 ${w} ${h}`} aria-hidden>
          {marks.map((m) => (
            <ShapeSvg key={m.n} m={m} w={w} h={h} />
          ))}
        </svg>
      )}
      <Labels marks={marks} />
    </div>
  )
}

/** One mark in a list: its number, its comment, and with onChange, editing and deleting. */
function MarkItem({
  m,
  screenshot,
  editing,
  onEdit,
  onChange,
  onDelete,
  onDone,
  onOpen,
}: {
  m: { n: number; text?: string }
  screenshot?: string
  editing?: boolean
  onEdit?: () => void
  onChange?: (text: string) => void
  onDelete?: () => void
  onDone?: () => void
  /** Shows the mark on its screenshot. */
  onOpen?: () => void
}) {
  const [text, setText] = React.useState(m.text ?? "")
  React.useEffect(() => {
    if (editing) setText(m.text ?? "")
  }, [editing, m.text])
  const save = () => {
    onChange?.(text.trim())
    onDone?.()
  }
  return (
    <li className="flex min-w-0 items-start gap-2 py-1.5" data-mark={m.n}>
      <MarkBadge n={m.n} className="mt-0.5" />
      <div className="min-w-0 flex-1">
        {screenshot && <div className="truncate text-2xs text-muted-foreground">{screenshot}</div>}
        {editing ? (
          <div className="space-y-1.5" data-mark-editor>
            <Textarea
              autoFocus
              value={text}
              maxLength={MARK_TEXT_MAX}
              rows={2}
              onChange={(e) => setText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                  e.preventDefault()
                  save()
                }
                if (e.key === "Escape") {
                  e.stopPropagation()
                  onDone?.()
                }
              }}
              placeholder="What about this spot? The agent reads this."
              aria-label={`Comment for mark ${m.n}`}
              className="min-h-14 text-sm"
            />
            <div className="flex justify-end gap-1.5">
              <Button size="sm" variant="ghost" onClick={onDone}>
                Cancel
              </Button>
              <Button size="sm" onClick={save} data-mark-save>
                <CheckIcon />
                Save
              </Button>
            </div>
          </div>
        ) : (
          <p className={cn("text-sm wrap-anywhere whitespace-pre-wrap", !m.text && "text-muted-foreground italic")} data-mark-text>
            {m.text || "No comment"}
          </p>
        )}
      </div>
      {!editing && onChange && (
        <div className="-mt-0.5 flex shrink-0">
          {onOpen && (
            <Button variant="ghost" size="icon-sm" onClick={onOpen} aria-label={`Show mark ${m.n} on its screenshot`} className="text-muted-foreground">
              <ImageIcon />
            </Button>
          )}
          <Button variant="ghost" size="icon-sm" onClick={onEdit} aria-label={`Edit mark ${m.n}`} data-mark-edit>
            <PencilIcon />
          </Button>
          <Button variant="ghost" size="icon-sm" onClick={onDelete} aria-label={`Delete mark ${m.n}`} data-mark-delete className="text-muted-foreground hover:text-st-failed">
            <Trash2Icon />
          </Button>
        </div>
      )}
    </li>
  )
}

/** The shape a new mark gets. */
export type Tool = "rect" | "arrow"

/** Marking a decision's screenshots: every draft mark (numbered across them), and changing them. */
export interface Review {
  marks: (DraftMark & { n: number })[]
  onAdd: (m: Omit<DraftMark, "id">) => string
  onChange: (id: string, text: string) => void
  onDelete: (id: string) => void
}

/** The mark whose comment is open, with the comment as typed so far. A fresh one was just drawn:
 * cancelling its comment takes it off again. */
export interface Sel {
  id: string
  fresh: boolean
  text: string
}

/** The mark at a tap on the screenshot (fractions of it), the last drawn first: inside a box, or
 * near an arrow. */
function markAt(marks: (Shape & { id: string })[], [x, y]: [number, number], w: number, h: number): string | undefined {
  const near = 12
  for (const m of [...marks].reverse()) {
    if (m.shape === "arrow" && m.points?.length === 2) {
      const [[x0, y0], [x1, y1]] = m.points.map(([px, py]) => [px * w, py * h]) as [[number, number], [number, number]]
      const [px, py] = [x * w, y * h]
      const len2 = (x1 - x0) ** 2 + (y1 - y0) ** 2
      const t = len2 ? Math.max(0, Math.min(1, ((px - x0) * (x1 - x0) + (py - y0) * (y1 - y0)) / len2)) : 0
      if (Math.hypot(px - (x0 + t * (x1 - x0)), py - (y0 + t * (y1 - y0))) <= near) return m.id
    } else if (x * w >= m.x * w - near / 2 && x * w <= (m.x + m.w) * w + near / 2 && y * h >= m.y * h - near / 2 && y * h <= (m.y + m.h) * h + near / 2) {
      return m.id
    }
  }
  return undefined
}

/** A screenshot as large as fits its box (never larger than it is), with the marks drawn on it.
 * With review, a tap on a mark or its number opens its comment; card, the comment, floats beside
 * the mark it belongs to. Only with a tool picked does a drag draw a new mark (a tap, a small
 * one); without one, a drag moves a zoomed screenshot about. Two fingers zoom into it and move it
 * about, to look at or mark a small spot on a phone. */
export function ScreenshotStage({
  a,
  review,
  tool = null,
  sel,
  onSel,
  card,
  onBack,
}: {
  a: Attachment
  review?: Review
  /** The shape a drag draws; null: a drag draws nothing. */
  tool?: Tool | null
  sel?: Sel | null
  onSel?: (s: Sel | null) => void
  /** The open comment, shown beside its mark. */
  card?: React.ReactNode
  /** A tap beside the screenshot. */
  onBack?: () => void
}) {
  const box = React.useRef<HTMLDivElement>(null)
  const { w: W, h: H } = useSize(box)
  const [natural, setNatural] = React.useState<{ w: number; h: number } | null>(null)
  const [drag, setDrag] = React.useState<{ p: [number, number]; q: [number, number]; id: number } | null>(null)
  const surface = React.useRef<HTMLDivElement>(null)
  // Two fingers zoom and pan (one draws): the screenshot scaled by s, moved by tx, ty.
  const [zoom, setZoom] = React.useState({ s: 1, tx: 0, ty: 0 })
  const fingers = React.useRef(new Map<number, [number, number]>())
  const pinch = React.useRef<{ d: number; m: [number, number]; z: typeof zoom } | null>(null)
  const pinched = React.useRef(false)
  // Without a tool, one pointer moves the zoomed screenshot (or taps a mark): where it went down.
  const pan = React.useRef<{ id: number; x: number; y: number; z: typeof zoom } | null>(null)
  const cardRef = React.useRef<HTMLDivElement>(null)
  const [cardH, setCardH] = React.useState(0)
  React.useLayoutEffect(() => {
    if (card && cardRef.current) setCardH(cardRef.current.offsetHeight)
  })
  const scale = natural && W > 0 && H > 0 ? Math.min(W / natural.w, H / natural.h, 1) : 0
  const w = natural ? Math.round(natural.w * scale) : 0
  const h = natural ? Math.round(natural.h * scale) : 0
  const ox = (W - w) / 2
  const oy = (H - h) / 2
  const two = () => {
    const [p, q] = [...fingers.current.values()] as [[number, number], [number, number]]
    const r = box.current!.getBoundingClientRect()
    return { d: Math.hypot(q[0] - p[0], q[1] - p[1]), m: [(p[0] + q[0]) / 2 - r.left, (p[1] + q[1]) / 2 - r.top] as [number, number] }
  }
  const here = review?.marks.filter((m) => m.attachment === a.id) ?? []
  const active = here.find((m) => m.id === sel?.id)
  const at = (e: React.PointerEvent): [number, number] => {
    const r = surface.current!.getBoundingClientRect()
    return [clamp01((e.clientX - r.left) / r.width), clamp01((e.clientY - r.top) / r.height)]
  }
  const draft = drag && tool ? { n: 0, ...shapeOf(tool, drag.p, drag.q) } : null

  // The comment beside its mark: below it, or above it when there is no room below, or over its
  // bottom when there is room for neither; within the box left to right.
  let cardStyle: React.CSSProperties | undefined
  if (card && active && w > 0) {
    const cw = Math.min(320, W - 16)
    const left = Math.max(8, Math.min(W - cw - 8, ox + zoom.tx + zoom.s * active.x * w))
    const below = oy + zoom.ty + zoom.s * (active.y + active.h) * h + 10
    const above = oy + zoom.ty + zoom.s * active.y * h - 10
    const top = below + cardH <= H - 8 ? below : above - cardH >= 8 ? above - cardH : Math.max(8, H - cardH - 8)
    cardStyle = { left, top, width: cw }
  }

  return (
    <div
      ref={box}
      className="relative size-full min-h-0 min-w-0 overflow-hidden"
      onClick={(e) => e.target === e.currentTarget && onBack?.()}
      data-stage={a.id}
    >
      {!natural && <span className="absolute inset-0 m-auto size-10 animate-pulse rounded-md bg-white/10" />}
      <div
        className={cn(
          "absolute overflow-hidden rounded-md shadow-2xl select-none",
          a.variant === "dark" && "bg-[oklch(0.17_0.004_286)]",
          a.variant === "light" && "bg-[oklch(0.985_0.001_286)]",
          !natural && "invisible",
        )}
        style={{
          left: ox,
          top: oy,
          width: w || undefined,
          height: h || undefined,
          transform: zoom.s !== 1 ? `translate(${zoom.tx}px, ${zoom.ty}px) scale(${zoom.s})` : undefined,
          transformOrigin: "0 0",
        }}
        data-shot
      >
        <img
          key={a.id}
          src={api.attachmentUrl(a.id)}
          alt={a.caption || "Screenshot"}
          draggable={false}
          decoding="async"
          onLoad={(e) => setNatural({ w: e.currentTarget.naturalWidth, h: e.currentTarget.naturalHeight })}
          className={cn("block", natural ? "size-full" : "max-h-full max-w-full")}
        />
        {w > 0 && (here.length > 0 || draft) && (
          <svg className="pointer-events-none absolute inset-0 size-full overflow-visible" viewBox={`0 0 ${w} ${h}`} aria-hidden>
            {here.map((m) => (
              <ShapeSvg key={m.id} m={m} w={w} h={h} active={active?.id === m.id} />
            ))}
            {draft && <ShapeSvg m={draft} w={w} h={h} active />}
          </svg>
        )}
        {review && (
          <div
            ref={surface}
            data-mark-surface
            data-drawing={tool ? "" : undefined}
            data-zoomed={zoom.s !== 1 ? "" : undefined}
            className={cn("absolute inset-0 touch-none", tool ? "cursor-crosshair" : zoom.s !== 1 && "cursor-grab active:cursor-grabbing")}
            onPointerDown={(e) => {
              if (e.pointerType === "mouse" && e.button !== 0) return
              e.preventDefault()
              e.currentTarget.setPointerCapture(e.pointerId)
              if (e.pointerType === "touch") {
                fingers.current.set(e.pointerId, [e.clientX, e.clientY])
                if (fingers.current.size === 2) {
                  // A second finger: a pinch, not a mark.
                  setDrag(null)
                  pan.current = null
                  pinched.current = true
                  pinch.current = { ...two(), z: zoom }
                  return
                }
                if (fingers.current.size > 2 || pinched.current) return
              }
              if (!tool) {
                pan.current = { id: e.pointerId, x: e.clientX, y: e.clientY, z: zoom }
                return
              }
              const p = at(e)
              setDrag({ p, q: p, id: e.pointerId })
            }}
            onPointerMove={(e) => {
              if (fingers.current.has(e.pointerId)) fingers.current.set(e.pointerId, [e.clientX, e.clientY])
              const pc = pinch.current
              if (pc && fingers.current.size === 2) {
                const { d, m } = two()
                const s = Math.min(6, Math.max(1, pc.z.s * (d / (pc.d || 1))))
                if (s === 1) return setZoom({ s: 1, tx: 0, ty: 0 })
                // The point of the screenshot under the fingers stays under them.
                const cx = (pc.m[0] - ox - pc.z.tx) / pc.z.s
                const cy = (pc.m[1] - oy - pc.z.ty) / pc.z.s
                return setZoom({ s, tx: m[0] - ox - s * cx, ty: m[1] - oy - s * cy })
              }
              const pn = pan.current
              if (pn && pn.id === e.pointerId) {
                if (pn.z.s !== 1) setZoom({ ...pn.z, tx: pn.z.tx + e.clientX - pn.x, ty: pn.z.ty + e.clientY - pn.y })
                return
              }
              if (!drag || drag.id !== e.pointerId) return
              const q = at(e)
              setDrag((d) => (d ? { ...d, q } : d))
            }}
            onPointerUp={(e) => {
              fingers.current.delete(e.pointerId)
              if (fingers.current.size < 2) pinch.current = null
              if (fingers.current.size === 0) pinched.current = false
              const pn = pan.current
              if (pn && pn.id === e.pointerId) {
                pan.current = null
                // A tap (not a drag) on a mark opens its comment.
                const hit = Math.hypot(e.clientX - pn.x, e.clientY - pn.y) < 6 ? markAt(here, at(e), w, h) : undefined
                if (hit) {
                  const m = here.find((x) => x.id === hit)!
                  onSel?.({ id: m.id, fresh: false, text: m.text ?? "" })
                }
                return
              }
              if (!drag || drag.id !== e.pointerId || !tool) return
              const q = at(e)
              setDrag(null)
              const tap = Math.hypot((q[0] - drag.p[0]) * w, (q[1] - drag.p[1]) * h) * zoom.s < 6
              const hit = tap ? markAt(here, q, w, h) : undefined
              if (hit) {
                const m = here.find((x) => x.id === hit)!
                onSel?.({ id: m.id, fresh: false, text: m.text ?? "" })
                return
              }
              const id = review.onAdd({ attachment: a.id, text: "", ...shapeOf(tool, drag.p, q) })
              onSel?.({ id, fresh: true, text: "" })
            }}
            onPointerCancel={(e) => {
              fingers.current.delete(e.pointerId)
              if (fingers.current.size < 2) pinch.current = null
              if (fingers.current.size === 0) pinched.current = false
              pan.current = null
              setDrag(null)
            }}
          />
        )}
        {here.map((m) => {
          const arrow = m.shape === "arrow" && m.points?.length === 2
          const [x, y] = arrow ? m.points![0]! : [m.x, m.y]
          const top = y < 0.08
          return (
            <button
              key={m.id}
              type="button"
              data-mark-label={m.n}
              onClick={() => onSel?.({ id: m.id, fresh: false, text: m.text ?? "" })}
              aria-label={`Mark ${m.n}${m.text ? `: ${m.text}` : ""}`}
              title={m.text || undefined}
              className="absolute grid size-8 place-items-center rounded-full outline-none focus-visible:ring-2 focus-visible:ring-white"
              // The number above a box's top left corner (inside it at the top edge), at an arrow's tail.
              style={{ left: `${x * 100}%`, top: `${y * 100}%`, transform: arrow ? "translate(-50%, -50%)" : top ? "translate(-4px, -4px)" : "translate(-8px, -29px)" }}
            >
              <MarkBadge n={m.n} className={cn("shadow-sm", active?.id === m.id && "ring-2 ring-white")} />
            </button>
          )
        })}
      </div>
      {zoom.s !== 1 && (
        <button
          type="button"
          onClick={() => setZoom({ s: 1, tx: 0, ty: 0 })}
          className="absolute top-2 left-2 z-10 rounded-full bg-black/70 px-3 py-1.5 text-xs text-white shadow outline-none focus-visible:ring-2 focus-visible:ring-white/60"
          data-zoom-reset
        >
          {Math.round(zoom.s * 100)}% · Fit
        </button>
      )}
      {cardStyle && (
        <div ref={cardRef} className="absolute z-10" style={cardStyle}>
          {card}
        </div>
      )}
    </div>
  )
}

/** A mark's comment, open on the screenshot: typed, saved (Enter), cancelled (Esc) or deleted. */
export function MarkCard({
  n,
  sel,
  onText,
  onSave,
  onCancel,
  onDelete,
  className,
}: {
  n: number
  sel: Sel
  onText: (text: string) => void
  onSave: () => void
  onCancel: () => void
  onDelete: () => void
  className?: string
}) {
  return (
    <div
      data-mark-editor
      data-mark-card={n}
      className={cn("space-y-2 rounded-lg border border-white/10 bg-zinc-900/95 p-2.5 text-white shadow-2xl backdrop-blur", className)}
      onPointerDown={(e) => e.stopPropagation()}
    >
      <div className="flex items-center gap-2 text-xs text-white/70">
        <MarkBadge n={n} />
        <span>{sel.fresh ? "New mark" : `Mark ${n}`}</span>
        <button
          type="button"
          onClick={onDelete}
          aria-label={`Delete mark ${n}`}
          data-mark-delete
          className="ml-auto grid size-8 place-items-center rounded-md text-white/60 outline-none hover:bg-white/10 hover:text-white focus-visible:ring-2 focus-visible:ring-white/60 md:size-7"
        >
          <Trash2Icon className="size-4" />
        </button>
      </div>
      <Textarea
        autoFocus
        value={sel.text}
        maxLength={MARK_TEXT_MAX}
        rows={2}
        onChange={(e) => onText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
            e.preventDefault()
            onSave()
          }
        }}
        placeholder="What about this spot? The agent reads this."
        aria-label={`Comment for mark ${n}`}
        className="min-h-16 border-white/15 bg-black/30 text-base text-white placeholder:text-white/40 md:text-sm"
      />
      <div className="flex justify-end gap-1.5">
        <Button size="sm" variant="ghost" className="h-9 text-white/80 hover:bg-white/10 hover:text-white md:h-8" onClick={onCancel} data-mark-cancel>
          Cancel
        </Button>
        <Button size="sm" className="h-9 md:h-8" onClick={onSave} data-mark-save>
          <CheckIcon />
          Save
        </Button>
      </div>
    </div>
  )
}

/** The Box and Arrow buttons, on a dark bar. None is picked at first, so a drag on the screenshot
 * (a finger on a phone) only looks; a tap on the picked one puts it down again. */
export function ToolPicker({ tool, onTool }: { tool: Tool | null; onTool: (t: Tool | null) => void }) {
  return (
    <span className="inline-flex overflow-hidden rounded-md border border-white/15" role="group" aria-label="Shape" data-mark-tools>
      {(
        [
          ["rect", "Box", SquareIcon],
          ["arrow", "Arrow", ArrowUpRightIcon],
        ] as const
      ).map(([t, label, Icon]) => (
        <button
          key={t}
          type="button"
          aria-pressed={tool === t}
          aria-label={`Mark with a ${label.toLowerCase()}`}
          title={tool === t ? `Stop marking` : `Mark with a ${label.toLowerCase()}`}
          onClick={() => onTool(tool === t ? null : t)}
          data-tool={t}
          className={cn(
            "inline-flex h-9 items-center gap-1.5 px-2.5 text-xs outline-none focus-visible:bg-white/15 md:h-8",
            tool === t ? "bg-white/15 text-white" : "text-white/60 hover:text-white",
          )}
        >
          <Icon className="size-4" />
          <span className="hidden sm:inline">{label}</span>
        </button>
      ))}
    </span>
  )
}

/** The draft marks of every screenshot, in one list: their comments, editing, deleting, and a way
 * to the mark on its screenshot. Before the first, how to draw one. */
export function DraftMarks({
  marks,
  images,
  onChange,
  onDelete,
  onOpen,
}: {
  marks: (DraftMark & { n: number })[]
  images: Attachment[]
  onChange: (id: string, text: string) => void
  onDelete: (id: string) => void
  onOpen: (attachment: string, mark?: string) => void
}) {
  const [editing, setEditing] = React.useState<string | null>(null)
  if (images.length === 0) return null
  if (marks.length === 0)
    return (
      <p className="flex items-start gap-1.5 text-xs leading-5 text-muted-foreground" data-marks-hint>
        <SquareDashedMousePointerIcon className="mt-0.5 size-3.5 shrink-0" />
        <span>Open a screenshot, pick Box or Arrow and drag on it to mark a spot with your comment. The agent gets each one.</span>
      </p>
    )
  const byId = new Map(images.map((a) => [a.id, a]))
  return (
    <section className="rounded-lg border px-3 py-1.5" data-draft-marks aria-label="Your marks">
      <div className="flex items-center gap-2 pt-1 text-xs text-muted-foreground">
        <span className="font-medium text-foreground">Your marks</span>
        <span className="tabular">{marks.length}</span>
        <span className="ml-auto">sent with your decision</span>
      </div>
      <ol className="divide-y divide-border/60">
        {marks.map((m) => {
          const shot = byId.get(m.attachment)
          return (
            <MarkItem
              key={m.id}
              m={m}
              screenshot={shot ? screenshotName(shot) : undefined}
              editing={editing === m.id}
              onEdit={() => setEditing(m.id)}
              onChange={(text) => onChange(m.id, text)}
              onDelete={() => onDelete(m.id)}
              onDone={() => setEditing(null)}
              onOpen={() => onOpen(m.attachment, m.id)}
            />
          )
        })}
      </ol>
    </section>
  )
}

/** A decision's marks, read only: each marked screenshot with its numbered marks, and its marks
 * listed beside it (below on a phone), with the copy the server drew for the agent. Marks of a
 * screenshot no longer there are listed alone. */
export function MarksView({ marks, attachments, marked, className }: { marks: ApprovalMark[]; attachments: Attachment[]; marked?: MarkedImage[] | null; className?: string }) {
  const groups = new Map<string, ApprovalMark[]>()
  for (const m of marks) groups.set(m.attachment, [...(groups.get(m.attachment) ?? []), m])
  const byId = new Map(attachments.map((a) => [a.id, a]))
  return (
    <div className={cn("space-y-3", className)} data-marks-view>
      {[...groups].map(([id, ms]) => {
        const a = byId.get(id)
        const png = marked?.find((x) => x.attachment === id)
        return (
          <div key={id} className="grid gap-3 md:grid-cols-[minmax(0,1fr)_16rem]" data-marked-shot={id}>
            {a ? <Shot a={a} marks={ms} /> : null}
            <div className={cn("min-w-0", !a && "md:col-span-2")}>
              <div className="flex min-w-0 items-center gap-2 text-2xs text-muted-foreground">
                <span className="min-w-0 truncate" title={ms[0]?.screenshot}>
                  {a ? screenshotName(a) : (ms[0]?.screenshot ?? "A deleted screenshot")}
                </span>
                {png && (
                  <a href={png.path} target="_blank" rel="noreferrer" className="ml-auto shrink-0 hover:text-foreground hover:underline" data-marked-png>
                    As the agent sees it
                  </a>
                )}
              </div>
              <ol className="divide-y divide-border/60">
                {ms.map((m) => (
                  <MarkItem key={m.n} m={m} />
                ))}
              </ol>
            </div>
          </div>
        )
      })}
    </div>
  )
}

/** "3 marks", for buttons and headings. */
export const marksCount = (n: number) => plural(n, "mark")
