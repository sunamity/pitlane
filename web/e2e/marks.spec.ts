import { spawn } from "node:child_process"
import { createHash } from "node:crypto"
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import type { BrowserContext, Locator, Page } from "@playwright/test"
import { accessTeam, closeAccessTeam } from "./access"
import { expect, hardened, test } from "./fixtures"
import { env, login, pl, sessionPost } from "./pitlane"

// Marks on an approval's screenshots, against a real server: the owner draws two marks with the
// mouse, edits one, deletes one, adds another on the other screenshot, and requests changes; the
// agent's wait prints the marks and saves the screenshots the server drew them on; a read login
// sees the marks without controls; the next round shows the previous round's marks; on a phone a
// mark is drawn with a finger, and the owner approves with it as a note.

const project = () => env("PITLANE_E2E_PROJECT")
const fake = (s: string) => createHash("sha1").update(s).digest("hex")
const BRANCH = `agent/inbox-marks-${Date.now()}`
const SUBJECT = `branch:${BRANCH}`

function newToken(scope: string): string {
  const out = pl(["token", "create", `e2e-marks-${scope}-${Date.now()}`, "--scope", scope])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  return token
}

/** Runs the CLI as the agent and resolves with its exit code and output. */
function plAsync(args: string[], extra: Record<string, string>): Promise<{ code: number; out: string }> {
  return new Promise((resolve) => {
    const p = spawn(env("PITLANE_E2E_BIN"), args, {
      cwd: env("PITLANE_E2E_REPO"),
      env: { ...process.env, HOME: env("PITLANE_E2E_HOME"), XDG_CONFIG_HOME: `${env("PITLANE_E2E_HOME")}/.config`, PITLANE_SERVER: env("PITLANE_E2E_URL"), ...extra },
    })
    let out = ""
    p.stdout.on("data", (d) => (out += d))
    p.stderr.on("data", (d) => (out += d))
    p.on("close", (code) => resolve({ code: code ?? -1, out }))
  })
}

async function theme(page: Page, t: "light" | "dark") {
  await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), t)
  await page.reload()
}

/** Waits until every image in loc has loaded. */
async function imagesLoaded(page: Page, loc: Locator) {
  await expect(loc.locator("img").first()).toBeVisible()
  await expect.poll(() => loc.locator("img").evaluateAll((is) => is.every((i) => (i as HTMLImageElement).complete && (i as HTMLImageElement).naturalWidth > 0))).toBe(true)
  await page.waitForTimeout(200)
}

/** Drags with the mouse across the drawing surface, from and to fractions of its size. */
async function dragMouse(page: Page, surface: Locator, from: [number, number], to: [number, number]) {
  const b = (await surface.boundingBox())!
  await page.mouse.move(b.x + b.width * from[0], b.y + b.height * from[1])
  await page.mouse.down()
  await page.mouse.move(b.x + b.width * to[0], b.y + b.height * to[1], { steps: 6 })
  await page.mouse.up()
}

/** A finger drags from one point of surface to another; during runs before it lifts. */
async function dragTouch(page: Page, surface: Locator, from: [number, number], to: [number, number], during?: () => Promise<void>) {
  const b = (await surface.boundingBox())!
  const cdp = await page.context().newCDPSession(page)
  const pt = (f: [number, number]) => [{ x: b.x + b.width * f[0], y: b.y + b.height * f[1], id: 1 }]
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: pt(from) })
  for (let i = 1; i <= 6; i++) {
    const t = i / 6
    await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: pt([from[0] + (to[0] - from[0]) * t, from[1] + (to[1] - from[1]) * t]) })
  }
  await during?.()
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] })
  await cdp.detach()
}

interface MarkJSON {
  n: number
  attachment: string
  shape: string
  x: number
  y: number
  w: number
  h: number
  text?: string
  screenshot?: string
}

test("marks on screenshots: drawn, edited, deleted, sent; the agent gets them drawn; the next round shows them; a finger draws one", async ({ page, browser }) => {
  test.setTimeout(300_000)
  const agent = newToken("submit")
  const agentEnv = { PITLANE_TOKEN: agent, PITLANE_AGENT: "coder", PITLANE_SESSION: "s-inbox", PITLANE_SESSION_TITLE: "Tidy the inbox", PITLANE_MODEL: "model-e2e" }
  const asAgent = (args: string[]) => pl(args, agentEnv)
  const work = mkdtempSync(join(env("PITLANE_E2E_HOME"), "marks-"))
  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) mkdirSync(shots, { recursive: true })
  const shot = async (p: Page, name: string, o: { fullPage?: boolean } = {}) => {
    if (shots) await p.screenshot({ path: `${shots}/${name}.png`, ...o })
  }
  const original = pl(["project", "get", project()])
  const projectFile = join(work, "project.yaml")
  const at = ["--project", project(), "--branch", BRANCH]
  let ownerCtx: BrowserContext | undefined
  let owner: Page | undefined
  try {
    // The agent's evidence: the queue in light and dark (real screenshots of this UI).
    await login(page, env("PITLANE_E2E_ADMIN"))
    await page.setViewportSize({ width: 1280, height: 800 })
    const files: Record<string, string> = {}
    for (const t of ["light", "dark"] as const) {
      await page.goto("/")
      await theme(page, t)
      await expect(page.getByRole("link", { name: "Queue" })).toBeVisible()
      await page.mouse.move(0, 0)
      files[t] = join(work, `${t}.png`)
      await page.screenshot({ path: files[t] })
    }
    // And a tall one: a whole page on a phone.
    await page.setViewportSize({ width: 390, height: 2400 })
    files.tall = join(work, "tall.png")
    await page.screenshot({ path: files.tall })
    await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
    const attach = (t: "light" | "dark", caption: string, file = files[t]!) =>
      (JSON.parse(asAgent(["attach", ...at, "--image", file, "--variant", t, "--role", "after", "--caption", caption, "--json"])) as { id: string }[])[0]!.id
    const light = attach("light", "Inbox")
    const dark = attach("dark", "Inbox")
    asAgent(["request-approval", ...at, "--head", fake("inbox 1"), "--title", "Tidy the inbox", "--summary", "The inbox, tidied. Light and dark."])

    // The owner, a person signed in through Access, on a desktop.
    const team = await accessTeam()
    ownerCtx = await browser.newContext({ baseURL: env("PITLANE_E2E_UI_URL"), viewport: { width: 1440, height: 900 },
      extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("operator@example.com") } })
    owner = hardened(await ownerCtx.newPage())
    await owner.goto("/approvals")
    const card = owner.locator(`[data-approval="${SUBJECT}"]`)
    await expect(card.locator("[data-gallery] [data-attachment]")).toHaveCount(2)
    await expect(card.locator(`[data-mark-open="${light}"]`)).toHaveText("Mark")

    // Two marks on the light screenshot with the mouse: a box, then an arrow.
    await card.locator(`[data-mark-open="${light}"]`).click()
    const marker = card.locator(`[data-marker="${light}"]`)
    const surface = marker.locator("[data-mark-surface]")
    await expect(surface).toBeVisible()
    await imagesLoaded(owner, marker)
    await dragMouse(owner, surface, [0.05, 0.08], [0.45, 0.3])
    const editor = marker.locator("[data-mark-editor] textarea")
    await expect(editor).toBeFocused()
    await editor.fill("The review link is weirdly hanging there")
    await marker.locator("[data-mark-save]").click()
    await marker.locator('[data-tool="arrow"]').click()
    await dragMouse(owner, surface, [0.85, 0.85], [0.6, 0.55])
    await editor.fill("This box is a mess")
    await editor.press("Enter")
    await expect(marker.locator("[data-marks-list] [data-mark]")).toHaveCount(2)
    await expect(marker.locator("[data-mark-label]")).toHaveCount(2)
    await expect(marker.locator('svg [data-shape="rect"]')).toHaveCount(1)
    await expect(marker.locator('svg [data-shape="arrow"]')).toHaveCount(1)
    await expect(card.locator(`[data-mark-open="${light}"]`)).toHaveText("2 marks")
    // Edit the first one's comment.
    await marker.locator('[data-mark="1"] [data-mark-edit]').click()
    await expect(editor).toHaveValue("The review link is weirdly hanging there")
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await owner.emulateMedia({ colorScheme: t }) // the system theme, live: no reload, so the drafts stay
        await marker.scrollIntoViewIfNeeded()
        await shot(owner, `marks-editor-${t}-1440`)
      }
    }
    await editor.fill("The review link hangs off the card")
    await marker.locator("[data-mark-save]").click()
    await expect(marker.locator('[data-mark="1"] [data-mark-text]')).toHaveText("The review link hangs off the card")
    // Delete the second.
    await marker.locator('[data-mark="2"] [data-mark-delete]').click()
    await expect(marker.locator("[data-marks-list] [data-mark]")).toHaveCount(1)
    await expect(marker.locator("[data-mark-label]")).toHaveCount(1)

    // Another on the dark screenshot: numbered 2; the light one's is listed under "Your marks".
    await card.locator(`[data-mark-open="${dark}"]`).click()
    const darkMarker = card.locator(`[data-marker="${dark}"]`)
    await imagesLoaded(owner, darkMarker)
    await dragMouse(owner, darkMarker.locator("[data-mark-surface]"), [0.3, 0.4], [0.7, 0.6])
    await darkMarker.locator("[data-mark-editor] textarea").fill("Too little contrast in dark")
    await darkMarker.locator("[data-mark-save]").click()
    await expect(darkMarker.locator('[data-mark="2"]')).toContainText("Too little contrast in dark")
    await expect(card.locator('[data-draft-marks] [data-mark="1"]')).toContainText("The review link hangs off the card")
    await expect(card.locator("[data-marks-count]")).toHaveAttribute("data-marks-count", "2")
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await owner.emulateMedia({ colorScheme: t })
        await darkMarker.scrollIntoViewIfNeeded()
        await owner.mouse.move(0, 0)
        await shot(owner, `marks-drawing-${t}-1440`)
      }
      await owner.emulateMedia({ colorScheme: "light" })
    }
    await darkMarker.locator("[data-marker-done]").click()
    await expect(card.locator("[data-marker]")).toHaveCount(0)
    await expect(card.locator("[data-draft-marks] [data-mark]")).toHaveCount(2)

    // Request changes: the marks say it, so the comment may stay short.
    const waited = plAsync(["approvals", ...at, "--wait"], agentEnv)
    await card.getByRole("button", { name: "Request changes" }).click()
    await expect(card.locator("[data-send-changes]")).toBeEnabled()
    await card.getByLabel("What should change").fill("Two things on the inbox.")
    await card.locator("[data-send-changes]").click()
    await expect(owner.getByText("Asked for changes on")).toBeVisible()

    // The agent: exit 3, each mark with its number and screenshot, the marked screenshots saved.
    const res = await waited
    expect(res.code, res.out).toBe(3)
    expect(res.out).toContain('1. "Inbox" (after, light), box at (5%, 8%) of 40% × 22%: The review link hangs off the card')
    expect(res.out).toContain('2. "Inbox" (after, dark), box at (30%, 40%) of 40% × 20%: Too little contrast in dark')
    const saved = [...res.out.matchAll(/^\s+(\/\S+-marked\.png)\s/gm)].map((m) => m[1]!)
    expect(saved, res.out).toHaveLength(2)
    for (const f of saved) {
      expect(existsSync(f), f).toBe(true)
      expect(readFileSync(f).subarray(0, 8).toString("latin1")).toBe("\x89PNG\r\n\x1a\n")
    }
    if (shots) saved.forEach((f, i) => copyFileSync(f, `${shots}/marks-rendered-for-agent-${i + 1}.png`))
    // The agent's poll: the decision's marks and the marked images, served to its token.
    const agentAuth = { Authorization: `Bearer ${agent}` }
    const ap = (await (await page.request.get(`/v1/projects/${project()}/approvals/${encodeURIComponent(SUBJECT)}`, { headers: agentAuth })).json()) as {
      decision: { marks: MarkJSON[]; marked: { attachment: string; path: string; marks: number[] }[] }
    }
    expect(ap.decision.marks.map((m) => [m.n, m.attachment, m.shape, m.text])).toEqual([
      [1, light, "rect", "The review link hangs off the card"],
      [2, dark, "rect", "Too little contrast in dark"],
    ])
    expect(ap.decision.marked.map((m) => [m.attachment, m.marks])).toEqual([
      [light, [1]],
      [dark, [2]],
    ])
    const png = await page.request.get(ap.decision.marked[0]!.path, { headers: agentAuth })
    expect(png.status()).toBe(200)
    expect(png.headers()["content-type"]).toBe("image/png")

    // The decided card shows the marks on the screenshots, with the copy the agent got.
    await owner.goto("/approvals?tab=decided")
    const decided = owner.locator(`[data-approval="${SUBJECT}"]`)
    const view = decided.locator("[data-decision] [data-marks-view]")
    await expect(view.locator("[data-marked-shot]")).toHaveCount(2)
    await expect(view.locator("[data-mark-label]")).toHaveCount(2)
    await expect(view.locator("[data-marked-png]")).toHaveCount(2)
    await expect(view.locator("[data-mark-edit]")).toHaveCount(0)
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await theme(owner, t)
        await imagesLoaded(owner, view)
        await decided.locator("[data-decision]").scrollIntoViewIfNeeded()
        await shot(owner, `marks-decided-${t}-1440`)
      }
      await owner.setViewportSize({ width: 390, height: 844 })
      await theme(owner, "dark")
      await imagesLoaded(owner, view)
      await decided.locator("[data-decision]").scrollIntoViewIfNeeded()
      await shot(owner, "marks-decided-dark-390")
      expect(await owner.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
      await owner.setViewportSize({ width: 1440, height: 900 })
      await owner.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }

    // A read login (vcs.expose: read for a moment) sees the marks and no controls.
    writeFileSync(projectFile, original.replace(/^vcs:\n(\s+)/m, "vcs:\n$1expose: read\n$1"))
    pl(["project", "apply", projectFile])
    const readCtx = await browser.newContext({ viewport: { width: 390, height: 844 } })
    const reader = hardened(await readCtx.newPage())
    await login(reader, newToken("read"))
    await reader.goto("/approvals?tab=decided")
    const readCard = reader.locator(`[data-approval="${SUBJECT}"]`)
    await expect(readCard.locator("[data-marks-view] [data-mark-label]")).toHaveCount(2)
    await expect(readCard.locator("[data-marks-view]")).toContainText("Too little contrast in dark")
    await expect(readCard.locator("[data-mark-open], [data-mark-edit], [data-mark-delete], [data-mark-surface], [data-decide]")).toHaveCount(0)
    expect(await reader.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    // Its marked copy follows the screenshot's visibility.
    expect((await reader.request.get(ap.decision.marked[1]!.path)).status()).toBe(200)
    await readCtx.close()
    writeFileSync(projectFile, original)
    pl(["project", "apply", projectFile])

    // The next round: new evidence; the card shows the previous round's marks on the old screenshots.
    const fixed = attach("light", "Inbox, tidied")
    const tall = attach("light", "Inbox on a phone", files.tall)
    asAgent(["request-approval", ...at, "--head", fake("inbox 2"), "--summary", "Moved the review link into the card; more contrast."])
    await owner.goto("/approvals")
    const next = owner.locator(`[data-approval="${SUBJECT}"]`)
    const prev = next.locator("[data-previous-round]")
    await expect(prev).toContainText("Previous round: 2 comments")
    await expect(prev).toContainText("Two things on the inbox.")
    await expect(prev.locator("[data-marked-shot]")).toHaveCount(2)
    await expect(prev.locator("[data-mark-label]")).toHaveCount(2)
    await expect(next.locator("[data-gallery] [data-attachment]")).toHaveCount(2)
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await theme(owner, t)
        await imagesLoaded(owner, prev)
        await next.scrollIntoViewIfNeeded()
        await shot(owner, `marks-next-round-${t}-1440`)
      }
      await owner.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }
    await ownerCtx.close()
    ownerCtx = undefined

    // On a phone: a finger draws a mark; the page does not scroll meanwhile; approve with it as a note.
    ownerCtx = await browser.newContext({ baseURL: env("PITLANE_E2E_UI_URL"), viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true,
      extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("operator@example.com") } })
    owner = hardened(await ownerCtx.newPage())
    await owner.goto("/approvals")
    await owner.evaluate(() => localStorage.setItem("pitlane-theme", "dark"))
    await owner.reload()
    const phone = owner.locator(`[data-approval="${SUBJECT}"]`)
    await phone.locator(`[data-mark-open="${fixed}"]`).tap()
    const phoneMarker = phone.locator(`[data-marker="${fixed}"]`)
    await imagesLoaded(owner, phoneMarker)
    const phoneSurface = phoneMarker.locator("[data-mark-surface]")
    await phoneSurface.scrollIntoViewIfNeeded()
    const scrolled = () => owner!.evaluate(() => Array.from(document.querySelectorAll("*")).reduce((s, el) => s + el.scrollTop, 0) + window.scrollY)
    const before = await scrolled()
    // Measured while the finger is still down: once it lifts, the new mark's comment box takes the
    // focus and is scrolled into view, as it should be.
    await dragTouch(owner, phoneSurface, [0.15, 0.6], [0.55, 0.2], async () => {
      expect(await scrolled(), "drawing does not scroll the page").toBe(before)
      await expect(phoneMarker.locator('svg [data-shape="rect"]'), "the box follows the finger").toHaveCount(1)
    })
    await phoneMarker.locator("[data-mark-editor] textarea").fill("A little more space above the list")
    // A person types the comment; Chromium takes a tap within a second of a drag dispatched over
    // CDP for part of that gesture and drops its click.
    await owner.waitForTimeout(2000)
    await phoneMarker.locator("[data-mark-save]").tap()
    await expect(phoneMarker.locator("[data-mark-editor]")).toHaveCount(0)
    await expect(phoneMarker.locator('[data-mark="1"] [data-mark-text]')).toHaveText("A little more space above the list")
    await expect(phoneMarker.locator("[data-mark-label]")).toHaveCount(1)
    expect(await owner.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await phoneMarker.scrollIntoViewIfNeeded()
    await shot(owner, "marks-drawing-dark-390")
    await phoneMarker.locator('[data-mark="1"] [data-mark-edit]').tap()
    await expect(phoneMarker.locator("[data-mark-editor] textarea")).toHaveValue("A little more space above the list")
    await shot(owner, "marks-editor-dark-390")
    await phoneMarker.locator("[data-mark-editor] textarea").press("Escape")
    await phone.locator("[data-previous-round]").scrollIntoViewIfNeeded()
    await shot(owner, "marks-next-round-dark-390")

    // A tall screenshot is scaled down to fit while marking, so a finger beside it still scrolls
    // the page (on it, the finger draws).
    await phone.locator(`[data-mark-open="${tall}"]`).tap()
    const tallMarker = phone.locator(`[data-marker="${tall}"]`)
    await imagesLoaded(owner, tallMarker)
    const tallSurface = tallMarker.locator("[data-mark-surface]")
    await tallSurface.scrollIntoViewIfNeeded()
    const sb = (await tallSurface.boundingBox())!
    const mb = (await tallMarker.boundingBox())!
    expect(sb.height, "the tall screenshot fits the screen").toBeLessThanOrEqual(844 * 0.7 + 1)
    expect(sb.x - mb.x, "room beside it").toBeGreaterThan(40)
    expect(await owner.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(owner, "marks-tall-dark-390")
    // The marker sits low on the page, so swipe towards the top, where there is room to scroll.
    const beside = await scrolled()
    expect(beside, "the page is scrolled down to the marker").toBeGreaterThan(100)
    {
      // The finger moves down beside the screenshot, which scrolls the page up.
      const cdp = await owner.context().newCDPSession(owner)
      const finger = (y: number) => [{ x: mb.x + 16, y, id: 1 }]
      const y0 = sb.y + sb.height * 0.3
      await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: finger(y0) })
      for (let i = 1; i <= 12; i++) await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: finger(y0 + 25 * i) })
      await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] })
      await cdp.detach()
    }
    await expect.poll(scrolled, { message: "a finger beside the screenshot scrolls the page" }).toBeLessThan(beside)
    await tallMarker.locator("[data-marker-done]").tap()
    const approved = plAsync(["approvals", ...at, "--wait"], agentEnv)
    await phone.locator("[data-approve]").tap()
    await expect(owner.getByText("Approved Tidy the inbox")).toBeVisible()
    const ok = await approved
    expect(ok.code, ok.out).toBe(0)
    expect(ok.out).toContain('1. "Inbox, tidied" (after, light), box at (15%, 20%) of 40% × 40%: A little more space above the list')
  } finally {
    writeFileSync(projectFile, original)
    pl(["project", "apply", projectFile])
    // Nothing left pending for the other specs.
    if (owner) {
      const path = `/v1/projects/${project()}/approvals/${encodeURIComponent(SUBJECT)}`
      const a = await owner.request.get(path)
      const ap = a.ok() ? ((await a.json()) as { state: string; request: number; evidence: number; head_sha?: string }) : undefined
      if (ap?.state === "pending") {
        const res = await sessionPost(owner, `${path}/decide`, { decision: "changes_requested", comment: "e2e cleanup", request: ap.request, evidence: ap.evidence, head_sha: ap.head_sha })
        if (!res.ok()) throw new Error(`cleanup: ${res.status()} ${await res.text()}`)
      }
    }
    await ownerCtx?.close()
    await closeAccessTeam()
  }
})
