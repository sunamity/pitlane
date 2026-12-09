// The shape a drag or a tap on a screenshot draws, as the server takes it (internal/store
// CheckMarks): fractions (0 to 1) of the screenshot from its top left; a box of some size within
// it, or an arrow between two distinct points of it. No imports: the e2e tests load it as is.

export type Point = [number, number]

export interface MarkShape {
  shape: "rect" | "arrow"
  x: number
  y: number
  w: number
  h: number
  points?: Point[]
}

export const clamp01 = (v: number) => Math.min(1, Math.max(0, v))
const round4 = (v: number) => Math.round(v * 10000) / 10000

/** The smallest box side, in fractions of the screenshot. */
export const MIN_SIDE = 0.01

/** lo..hi widened to at least MIN_SIDE within 0..1: at the far edge it grows back inward. */
function atLeast(lo: number, hi: number): Point {
  if (hi - lo >= MIN_SIDE) return [lo, hi]
  if (lo + MIN_SIDE <= 1) return [lo, lo + MIN_SIDE]
  return [1 - MIN_SIDE, 1]
}

/** The shape a drag from p to q draws with tool; a tap (no drag) draws a box around the spot, or an
 * arrow pointing at it. */
export function shapeOf(tool: "rect" | "arrow", p: Point, q: Point): MarkShape {
  p = [clamp01(p[0]), clamp01(p[1])]
  q = [clamp01(q[0]), clamp01(q[1])]
  const tap = Math.hypot(q[0] - p[0], q[1] - p[1]) < 0.015
  if (tool === "arrow") {
    let tail = p
    if (tap) tail = [q[0] - 0.08 < 0 ? q[0] + 0.08 : q[0] - 0.08, q[1] - 0.1 < 0 ? q[1] + 0.1 : q[1] - 0.1]
    const pts: Point[] = [
      [round4(tail[0]), round4(tail[1])],
      [round4(q[0]), round4(q[1])],
    ]
    return { shape: "arrow", points: pts, x: Math.min(pts[0]![0], pts[1]![0]), y: Math.min(pts[0]![1], pts[1]![1]), w: Math.abs(pts[0]![0] - pts[1]![0]), h: Math.abs(pts[0]![1] - pts[1]![1]) }
  }
  let [x0, x1] = [Math.min(p[0], q[0]), Math.max(p[0], q[0])]
  let [y0, y1] = [Math.min(p[1], q[1]), Math.max(p[1], q[1])]
  if (tap) {
    ;[x0, x1] = [clamp01(q[0] - 0.08), clamp01(q[0] + 0.08)]
    ;[y0, y1] = [clamp01(q[1] - 0.06), clamp01(q[1] + 0.06)]
  }
  ;[x0, x1] = atLeast(x0, x1)
  ;[y0, y1] = atLeast(y0, y1)
  const x = round4(x0)
  const y = round4(y0)
  // Rounded, the box still ends within the screenshot, and still has its size.
  return { shape: "rect", x, y, w: Math.min(round4(x1 - x0), round4(1 - x)), h: Math.min(round4(y1 - y0), round4(1 - y)) }
}
