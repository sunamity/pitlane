// Marks: a person's comments on spots of an approval's screenshots. Drawn on a screenshot (a box,
// or an arrow) with the mouse or a finger, numbered on it and listed beside it (below on a phone),
// each with its comment; sent with the decision, which the server draws on a copy of the
// screenshot for the agent. Coordinates are fractions (0 to 1) of the screenshot's size.
import * as React from "react"
import { ArrowUpRightIcon, CheckIcon, ImageIcon, PencilIcon, SquareIcon, Trash2Icon } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Textarea } from "@/components/ui/textarea"
import * as api from "@/lib/api/client"
import type { ApprovalMark, Attachment, MarkedImage } from "@/lib/api/types"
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

/** A screenshot at its own aspect with marks drawn over it; children go over it too (the drawing
 * surface). */
function Shot({ a, marks, active, draft, children, className }: { a: Attachment; marks: Shape[]; active?: number; draft?: Shape | null; children?: React.ReactNode; className?: string }) {
  const ref = React.useRef<HTMLDivElement>(null)
  const { w, h } = useSize(ref)
  return (
    <div
      ref={ref}
      className={cn(
        "relative overflow-hidden rounded-md border bg-subtle select-none",
        a.variant === "dark" && "bg-[oklch(0.17_0.004_286)]",
        a.variant === "light" && "bg-[oklch(0.985_0.001_286)]",
        className,
      )}
    >
      <img src={api.attachmentUrl(a.id)} alt={a.caption || "Screenshot"} draggable={false} className="block h-auto w-full" />
      {w > 0 && (
        <svg className="pointer-events-none absolute inset-0 size-full overflow-visible" viewBox={`0 0 ${w} ${h}`} aria-hidden>
          {marks.map((m) => (
            <ShapeSvg key={m.n} m={m} w={w} h={h} active={active === m.n} />
          ))}
          {draft && <ShapeSvg m={draft} w={w} h={h} active />}
        </svg>
      )}
      <Labels marks={marks} />
      {children}
    </div>
  )
}

const clamp01 = (v: number) => Math.min(1, Math.max(0, v))
const round4 = (v: number) => Math.round(v * 10000) / 10000

/** The shape a drag from p to q draws with tool; a tap (no drag) draws a box around the spot, or an
 * arrow pointing at it. */
function shapeOf(tool: "rect" | "arrow", p: [number, number], q: [number, number]): Omit<api.NewMark, "attachment" | "text"> {
  const tap = Math.hypot(q[0] - p[0], q[1] - p[1]) < 0.015
  if (tool === "arrow") {
    let tail = p
    if (tap) tail = [clamp01(q[0] - 0.08 < 0 ? q[0] + 0.08 : q[0] - 0.08), clamp01(q[1] - 0.1 < 0 ? q[1] + 0.1 : q[1] - 0.1)]
    const pts: [number, number][] = [
      [round4(tail[0]), round4(tail[1])],
      [round4(q[0]), round4(q[1])],
    ]
    return { shape: "arrow", points: pts, x: Math.min(pts[0]![0], pts[1]![0]), y: Math.min(pts[0]![1], pts[1]![1]), w: Math.abs(pts[0]![0] - pts[1]![0]), h: Math.abs(pts[0]![1] - pts[1]![1]) }
  }
  let x0 = Math.min(p[0], q[0])
  let y0 = Math.min(p[1], q[1])
  let x1 = Math.max(p[0], q[0])
  let y1 = Math.max(p[1], q[1])
  if (tap) {
    x0 = clamp01(q[0] - 0.08)
    x1 = clamp01(q[0] + 0.08)
    y0 = clamp01(q[1] - 0.06)
    y1 = clamp01(q[1] + 0.06)
  }
  if (x1 - x0 < 0.01) x1 = Math.min(1, x0 + 0.01)
  if (y1 - y0 < 0.01) y1 = Math.min(1, y0 + 0.01)
  const x = round4(x0)
  const y = round4(y0)
  return { shape: "rect", x, y, w: round4(Math.min(x1 - x0, 1 - x)), h: round4(Math.min(y1 - y0, 1 - y)) }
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

/** Drawing marks on one screenshot: a box (default) or an arrow, by dragging or tapping; each new
 * mark opens its comment. The marks of the other screenshots keep their numbers. */
export function Marker({
  a,
  marks,
  onAdd,
  onChange,
  onDelete,
  onClose,
}: {
  a: Attachment
  /** Every draft mark of the decision, numbered. */
  marks: (DraftMark & { n: number })[]
  onAdd: (m: Omit<DraftMark, "id">) => string
  onChange: (id: string, text: string) => void
  onDelete: (id: string) => void
  onClose: () => void
}) {
  const [tool, setTool] = React.useState<"rect" | "arrow">("rect")
  const [drag, setDrag] = React.useState<{ p: [number, number]; q: [number, number]; id: number } | null>(null)
  const [editing, setEditing] = React.useState<string | null>(null)
  const surface = React.useRef<HTMLDivElement>(null)
  const here = marks.filter((m) => m.attachment === a.id)
  const at = (e: React.PointerEvent): [number, number] => {
    const r = surface.current!.getBoundingClientRect()
    return [clamp01((e.clientX - r.left) / r.width), clamp01((e.clientY - r.top) / r.height)]
  }
  const draft = drag ? { n: 0, ...shapeOf(tool, drag.p, drag.q) } : null
  const editingN = here.find((m) => m.id === editing)?.n
  return (
    <section className="space-y-2 rounded-lg border bg-background p-2.5 md:p-3" data-marker={a.id} aria-label={`Marking ${screenshotName(a)}`}>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span className="min-w-0 flex-1 truncate text-sm font-medium" title={screenshotName(a)}>
          {screenshotName(a)}
        </span>
        <span className="inline-flex overflow-hidden rounded-md border" role="group" aria-label="Shape" data-mark-tools>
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
              onClick={() => setTool(t)}
              data-tool={t}
              className={cn("inline-flex h-8 items-center gap-1 px-2.5 text-xs outline-none focus-visible:bg-hover md:h-7", tool === t ? "bg-muted text-foreground" : "text-muted-foreground hover:text-foreground")}
            >
              <Icon className="size-3.5" />
              {label}
            </button>
          ))}
        </span>
        <Button size="sm" variant="outline" className="h-8 md:h-7" onClick={onClose} data-marker-done>
          Done
        </Button>
      </div>
      <div className="grid gap-3 md:grid-cols-[minmax(0,1fr)_16rem]">
        <Shot a={a} marks={here} active={editingN} draft={draft}>
          <div
            ref={surface}
            data-mark-surface
            className="absolute inset-0 cursor-crosshair touch-none"
            onPointerDown={(e) => {
              if (e.pointerType === "mouse" && e.button !== 0) return
              e.preventDefault()
              e.currentTarget.setPointerCapture(e.pointerId)
              const p = at(e)
              setDrag({ p, q: p, id: e.pointerId })
            }}
            onPointerMove={(e) => {
              if (!drag || drag.id !== e.pointerId) return
              const q = at(e)
              setDrag((d) => (d ? { ...d, q } : d))
            }}
            onPointerUp={(e) => {
              if (!drag || drag.id !== e.pointerId) return
              const q = at(e)
              setDrag(null)
              const id = onAdd({ attachment: a.id, text: "", ...shapeOf(tool, drag.p, q) })
              setEditing(id)
            }}
            onPointerCancel={() => setDrag(null)}
          />
        </Shot>
        <div className="min-w-0">
          {here.length === 0 ? (
            <p className="text-xs leading-5 text-muted-foreground" data-marks-empty>
              Drag on the screenshot to mark a spot{tool === "arrow" ? " with an arrow" : ""}, or tap it. Each mark gets a number and your comment.
            </p>
          ) : (
            <ol className="divide-y divide-border/60" data-marks-list>
              {here.map((m) => (
                <MarkItem
                  key={m.id}
                  m={m}
                  editing={editing === m.id}
                  onEdit={() => setEditing(m.id)}
                  onChange={(text) => onChange(m.id, text)}
                  onDelete={() => {
                    onDelete(m.id)
                    if (editing === m.id) setEditing(null)
                  }}
                  onDone={() => setEditing(null)}
                />
              ))}
            </ol>
          )}
        </div>
      </div>
    </section>
  )
}

/** The draft marks of screenshots not being marked now, in one list: their comments, editing,
 * deleting, and a way back to the screenshot. */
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
  onOpen: (attachment: string) => void
}) {
  const [editing, setEditing] = React.useState<string | null>(null)
  if (marks.length === 0) return null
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
              onOpen={() => onOpen(m.attachment)}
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
