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
    await expect(card.locator("[data-marks-hint]")).toBeVisible()
    await expect(card.locator("[data-tile-marks]")).toHaveCount(0)

    // The light screenshot opens in the viewer, where it is marked: a box, then an arrow, with the mouse.
    await card.locator(`[data-attachment="${light}"] button`).first().click()
    const box = owner.locator("[data-lightbox]")
    const stage = box.locator(`[data-stage="${light}"]`)
    const surface = stage.locator("[data-mark-surface]")
    await expect(surface).toBeVisible()
    await imagesLoaded(owner, stage)
    // No tool is picked at first: a drag only looks, and draws nothing.
    await expect(box.locator("[data-tool][aria-pressed=true]")).toHaveCount(0)
    await dragMouse(owner, surface, [0.05, 0.08], [0.45, 0.3])
    await expect(stage.locator("[data-mark-label]"), "a drag without a tool draws nothing").toHaveCount(0)
    await expect(box.locator("[data-mark-editor]")).toHaveCount(0)
    await box.locator('[data-tool="rect"]').click()
    await expect(box.locator('[data-tool="rect"]')).toHaveAttribute("aria-pressed", "true")
    await dragMouse(owner, surface, [0.05, 0.08], [0.45, 0.3])
    const editor = box.locator("[data-mark-editor] textarea")
    await expect(editor).toBeFocused()
    // On a wide screen the comment opens on the screenshot, beside its mark (below it).
    await expect(stage.locator("[data-mark-editor]")).toBeVisible()
    {
      const s = (await surface.boundingBox())!
      const c = (await stage.locator("[data-mark-editor]").boundingBox())!
      expect(c.y, "the comment is below the mark").toBeGreaterThan(s.y + s.height * 0.3)
      expect(c.x, "and starts at its left edge").toBeLessThan(s.x + s.width * 0.1)
    }
    await editor.fill("The review link is weirdly hanging there")
    await box.locator("[data-mark-save]").click()
    await expect(box.locator("[data-mark-editor]")).toHaveCount(0)
    await box.locator('[data-tool="arrow"]').click()
    await dragMouse(owner, surface, [0.85, 0.85], [0.6, 0.55])
    await editor.fill("This box is a mess")
    await editor.press("Enter")
    await expect(box.locator("[data-mark-editor]")).toHaveCount(0)
    await expect(stage.locator("[data-mark-label]")).toHaveCount(2)
    await expect(stage.locator('svg [data-shape="rect"]')).toHaveCount(1)
    await expect(stage.locator('svg [data-shape="arrow"]')).toHaveCount(1)
    await expect(box.locator("[data-filmstrip] button").first()).toHaveAccessibleName(/2 marks$/)
    // A new mark whose comment is cancelled (Esc) goes again; the viewer stays.
    await box.locator('[data-tool="rect"]').click()
    await dragMouse(owner, surface, [0.5, 0.5], [0.7, 0.7])
    await expect(editor).toBeFocused()
    await owner.keyboard.press("Escape")
    await expect(stage.locator("[data-mark-label]")).toHaveCount(2)
    await expect(box).toBeVisible()
    // Edit the first one's comment: a tap on its number, or inside the box, opens it.
    await stage.locator('[data-mark-label="1"]').click()
    await expect(editor).toHaveValue("The review link is weirdly hanging there")
    await box.locator("[data-mark-cancel]").click()
    await dragMouse(owner, surface, [0.25, 0.2], [0.25, 0.2])
    await expect(editor).toHaveValue("The review link is weirdly hanging there")
    await expect(stage.locator("[data-mark-label]"), "a tap on a mark draws none").toHaveCount(2)
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await owner.emulateMedia({ colorScheme: t }) // the system theme, live: no reload, so the drafts stay
        await shot(owner, `marks-editor-${t}-1440`)
      }
    }
    await editor.fill("The review link hangs off the card")
    await box.locator("[data-mark-save]").click()
    await expect(stage.locator('[data-mark-label="1"]')).toHaveAccessibleName("Mark 1: The review link hangs off the card")
    // Delete the second.
    await stage.locator('[data-mark-label="2"]').click()
    await box.locator("[data-mark-delete]").click()
    await expect(stage.locator("[data-mark-label]")).toHaveCount(1)

    // On to the dark screenshot (the filmstrip): its mark is numbered 2.
    await box.locator("[data-filmstrip] button").nth(1).click()
    const darkStage = box.locator(`[data-stage="${dark}"]`)
    await imagesLoaded(owner, darkStage)
    await dragMouse(owner, darkStage.locator("[data-mark-surface]"), [0.3, 0.4], [0.7, 0.6])
    await expect(box.locator('[data-mark-card="2"]')).toBeVisible()
    await editor.fill("Too little contrast in dark")
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await owner.emulateMedia({ colorScheme: t })
        await shot(owner, `marks-drawing-${t}-1440`)
      }
      await owner.emulateMedia({ colorScheme: "light" })
    }
    // Moving on keeps the comment as typed; Esc then closes the viewer.
    await box.locator("[data-filmstrip] button").nth(0).click()
    await expect(box.locator(`[data-stage="${light}"]`)).toBeVisible()
    await owner.keyboard.press("Escape")
    await expect(box).toHaveCount(0)
    await expect(card.locator(`[data-attachment="${light}"] [data-tile-marks]`)).toHaveAttribute("data-tile-marks", "1")
    await expect(card.locator(`[data-attachment="${dark}"] [data-tile-marks]`)).toHaveAttribute("data-tile-marks", "1")
    await expect(card.locator("[data-draft-marks] [data-mark]")).toHaveCount(2)
    await expect(card.locator('[data-draft-marks] [data-mark="1"]')).toContainText("The review link hangs off the card")
    await expect(card.locator('[data-draft-marks] [data-mark="2"]')).toContainText("Too little contrast in dark")
    await expect(card.locator("[data-marks-count]")).toHaveAttribute("data-marks-count", "2")
    // The list opens a mark on its screenshot, with its comment open.
    await card.locator('[data-draft-marks] [data-mark="2"]').getByRole("button", { name: "Show mark 2 on its screenshot" }).click()
    await expect(box.locator(`[data-stage="${dark}"]`)).toBeVisible()
    await expect(editor).toHaveValue("Too little contrast in dark")
    await owner.keyboard.press("Escape")
    await owner.keyboard.press("Escape")
    await expect(box).toHaveCount(0)
    if (shots) {
      await card.locator("[data-draft-marks]").scrollIntoViewIfNeeded()
      await shot(owner, "marks-card-light-1440")
    }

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
    await phone.locator(`[data-attachment="${fixed}"] button`).first().tap()
    const phoneBox = owner.locator("[data-lightbox]")
    const phoneStage = phoneBox.locator(`[data-stage="${fixed}"]`)
    await imagesLoaded(owner, phoneStage)
    const phoneSurface = phoneStage.locator("[data-mark-surface]")
    const scrolled = () => owner!.evaluate(() => Array.from(document.querySelectorAll("*")).reduce((s, el) => s + el.scrollTop, 0) + window.scrollY)
    const before = await scrolled()
    // Without a tool a finger only looks: it draws nothing, and the page stays.
    await dragTouch(owner, phoneSurface, [0.5, 0.6], [0.5, 0.3])
    await expect(phoneStage.locator("[data-mark-label]"), "a finger without a tool draws nothing").toHaveCount(0)
    await expect(phoneBox.locator("[data-mark-editor]")).toHaveCount(0)
    expect(await scrolled(), "nor scrolls the page").toBe(before)
    await owner.waitForTimeout(1000)
    await phoneBox.locator('[data-tool="rect"]').tap()
    await expect(phoneBox.locator('[data-tool="rect"]')).toHaveAttribute("aria-pressed", "true")
    // Measured while the finger is still down: once it lifts, the new mark's comment box takes the focus.
    await dragTouch(owner, phoneSurface, [0.15, 0.6], [0.55, 0.2], async () => {
      expect(await scrolled(), "drawing does not scroll the page").toBe(before)
      await expect(phoneStage.locator('svg [data-shape="rect"]'), "the box follows the finger").toHaveCount(1)
      await expect(phoneBox.locator("[data-lightbox-count]"), "nor moves to another screenshot").toHaveText("1 / 2")
    })
    // On a phone the comment is docked at the bottom, under the screenshot, which stays in view.
    const phoneEditor = phoneBox.locator("[data-mark-editor]")
    await expect(phoneEditor).toBeVisible()
    await expect(phoneStage.locator("[data-mark-editor]")).toHaveCount(0)
    {
      const e = (await phoneEditor.boundingBox())!
      const s = (await phoneSurface.boundingBox())!
      expect(e.y, "below the screenshot").toBeGreaterThanOrEqual(s.y + s.height - 1)
      expect(e.width, "the width of the screen").toBeGreaterThan(380)
    }
    await phoneEditor.locator("textarea").fill("A little more space above the list")
    // A person types the comment; Chromium takes a tap within a second of a drag dispatched over
    // CDP for part of that gesture and drops its click.
    await owner.waitForTimeout(2000)
    await shot(owner, "marks-editor-dark-390")
    await phoneBox.locator("[data-mark-save]").tap()
    await expect(phoneEditor).toHaveCount(0)
    await expect(phoneStage.locator('[data-mark-label="1"]')).toHaveAccessibleName("Mark 1: A little more space above the list")
    await expect(phoneStage.locator("[data-mark-label]")).toHaveCount(1)
    expect(await owner.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(owner, "marks-drawing-dark-390")

    // A swipe beside the screenshot moves to the next one, the tall one, which fits the screen.
    {
      const s = (await phoneSurface.boundingBox())!
      const cdp = await owner.context().newCDPSession(owner)
      const finger = (x: number) => [{ x, y: Math.min(s.y + s.height + 40, 600), id: 1 }]
      await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: finger(320) })
      for (let i = 1; i <= 8; i++) await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: finger(320 - 25 * i) })
      await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] })
      await cdp.detach()
    }
    await expect(phoneBox.locator("[data-lightbox-count]")).toHaveText("2 / 2")
    const tallStage = phoneBox.locator(`[data-stage="${tall}"]`)
    await imagesLoaded(owner, tallStage)
    const sb = (await tallStage.locator("[data-mark-surface]").boundingBox())!
    expect(sb.y, "the tall screenshot fits the screen").toBeGreaterThanOrEqual(0)
    expect(sb.y + sb.height, "the tall screenshot fits the screen").toBeLessThanOrEqual(844)
    expect(sb.x, "room beside it").toBeGreaterThan(40)
    await shot(owner, "marks-tall-dark-390")
    // Two fingers zoom into it (a pinch draws nothing); Fit zooms out again.
    {
      const cdp = await owner.context().newCDPSession(owner)
      const cx = sb.x + sb.width / 2
      const cy = sb.y + sb.height * 0.25
      const pts = (d: number) => [
        { x: cx - d, y: cy, id: 1 },
        { x: cx + d, y: cy, id: 2 },
      ]
      await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: pts(20) })
      for (let i = 1; i <= 8; i++) await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: pts(20 + 5 * i) })
      await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] })
      await cdp.detach()
    }
    await expect(tallStage.locator("[data-zoom-reset]")).toHaveText("300% · Fit")
    await expect(tallStage.locator("[data-mark-label]"), "a pinch draws no mark").toHaveCount(0)
    await expect(phoneBox.locator("[data-mark-editor]")).toHaveCount(0)
    const zoomed = (await tallStage.locator("[data-mark-surface]").boundingBox())!
    expect(zoomed.width, "zoomed in three times").toBeCloseTo(sb.width * 3, -1)
    // With the tool put down, one finger moves the zoomed screenshot about and draws nothing.
    await owner.waitForTimeout(1000)
    await phoneBox.locator('[data-tool="rect"]').tap()
    await expect(phoneBox.locator("[data-tool][aria-pressed=true]")).toHaveCount(0)
    await owner.waitForTimeout(1000)
    await dragTouch(owner, tallStage.locator("[data-mark-surface]"), [0.5, 0.3], [0.5, 0.2])
    await expect(tallStage.locator("[data-mark-label]"), "a finger without a tool draws no mark").toHaveCount(0)
    await expect(phoneBox.locator("[data-mark-editor]")).toHaveCount(0)
    await expect(tallStage.locator("[data-zoom-reset]"), "and keeps the zoom").toHaveText("300% · Fit")
    {
      const moved = (await tallStage.locator("[data-mark-surface]").boundingBox())!
      expect(moved.y, "it moved the screenshot up").toBeLessThan(zoomed.y - 20)
    }
    await owner.waitForTimeout(2000)
    await tallStage.locator("[data-zoom-reset]").tap()
    await expect(tallStage.locator("[data-zoom-reset]")).toHaveCount(0)
    await phoneBox.locator("[data-viewer-close]").tap()
    await expect(phoneBox).toHaveCount(0)
    await expect(phone.locator(`[data-attachment="${fixed}"] [data-tile-marks]`)).toHaveAttribute("data-tile-marks", "1")
    await phone.locator("[data-draft-marks]").scrollIntoViewIfNeeded()
    await shot(owner, "marks-card-dark-390")
    await phone.locator("[data-previous-round]").scrollIntoViewIfNeeded()
    await shot(owner, "marks-next-round-dark-390")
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
