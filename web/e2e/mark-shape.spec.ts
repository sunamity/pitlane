// The shapes a drag or a tap draws (web/src/lib/mark-shape.ts) are always ones the server takes
// (internal/store CheckMarks): a box of some size within the screenshot, an arrow between two
// points of it. No page: the module is loaded as is.
import { expect, test } from "@playwright/test"
import { MIN_SIDE, shapeOf, type MarkShape, type Point } from "../src/lib/mark-shape"

function takes(m: MarkShape, label: string) {
  const within = (v: number) => v >= 0 && v <= 1
  if (m.shape === "arrow") {
    const [a, b] = m.points!
    expect(within(a![0]) && within(a![1]) && within(b![0]) && within(b![1]), `${label}: ${JSON.stringify(m)}`).toBe(true)
    expect(a![0] !== b![0] || a![1] !== b![1], `${label}: one point`).toBe(true)
    return
  }
  expect(m.w > 0 && m.h > 0, `${label}: no size ${JSON.stringify(m)}`).toBe(true)
  expect(within(m.x) && within(m.y) && m.x + m.w <= 1 + 1e-9 && m.y + m.h <= 1 + 1e-9, `${label}: off it ${JSON.stringify(m)}`).toBe(true)
}

test("a box dragged along the right or bottom edge has a size, inside the screenshot", () => {
  // Pressed on the very edge, dragged along it or beyond it (the pointer's place is clamped).
  for (const [p, q] of [
    [[1, 0.3], [1, 0.6]],
    [[1, 0.3], [1.2, 0.3]],
    [[0.4, 1], [0.7, 1]],
    [[1, 1], [1, 1]],
    [[1, 1], [1.3, 1.4]],
    [[0, 0], [0, 0]],
    [[0.995, 0.999], [1, 1]],
  ] as [Point, Point][]) {
    const m = shapeOf("rect", p, q)
    takes(m, `${p} → ${q}`)
    expect(m.w, `${p} → ${q}`).toBeGreaterThanOrEqual(MIN_SIDE - 1e-9)
    expect(m.h, `${p} → ${q}`).toBeGreaterThanOrEqual(MIN_SIDE - 1e-9)
  }
  expect(shapeOf("rect", [1, 0.3], [1, 0.6])).toEqual({ shape: "rect", x: 0.99, y: 0.3, w: 0.01, h: 0.3 })
})

test("any drag or tap draws a shape the server takes", () => {
  let seed = 7
  const rand = () => ((seed = (seed * 1103515245 + 12345) % 2 ** 31) / 2 ** 31) * 1.2 - 0.1 // a little beyond the edges too
  const edges = [0, 0.0001, 0.005, 0.5, 0.995, 0.9999, 1]
  const points: Point[] = []
  for (const x of edges) for (const y of edges) points.push([x, y])
  for (let i = 0; i < 400; i++) points.push([rand(), rand()])
  for (const tool of ["rect", "arrow"] as const) {
    for (let i = 0; i < points.length; i++) {
      const p = points[i]!
      for (const q of [p, points[(i * 7 + 3) % points.length]!, [p[0] + 0.004, p[1] - 0.003] as Point]) takes(shapeOf(tool, p, q), `${tool} ${p} → ${q}`)
    }
  }
})
