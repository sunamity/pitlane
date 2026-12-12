import { spawn } from "node:child_process"
import { createHash } from "node:crypto"
import { mkdirSync, mkdtempSync, readdirSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import type { Browser, BrowserContext, Page } from "@playwright/test"
import { accessTeam, closeAccessTeam } from "./access"
import { expect, hardened, test } from "./fixtures"
import { env, login, pl, sessionPost } from "./pitlane"

// Approvals against a real server, with the stand-in GitHub of run.sh: an agent (a submit token)
// attaches real screenshots of this UI in light and dark, before and after, a video and a preview
// link, asks for approval and waits; the owner approves on a phone; a read login sees the card
// and no buttons.

const project = () => env("PITLANE_E2E_PROJECT")
const fake = (s: string) => createHash("sha1").update(s).digest("hex")

function newToken(scope: string): string {
  const out = pl(["token", "create", `e2e-approvals-${scope}-${Date.now()}`, "--scope", scope])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  return token
}

async function setGitHub(state: object) {
  const res = await fetch(`${env("PITLANE_E2E_GITHUB_URL")}/_fake/state`, { method: "POST", body: JSON.stringify(state) })
  if (res.status !== 204) throw new Error(`fake GitHub: ${res.status}`)
}

/** Runs the CLI as the agent and resolves with its exit code and output (for --wait). */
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

/** Screenshots of this UI to attach: the queue, then grouped by branch (the "change"). */
async function shootEvidence(page: Page, dir: string) {
  const files: Record<string, string> = {}
  await page.setViewportSize({ width: 1280, height: 800 })
  for (const [name, path, t] of [
    ["before-light", "/", "light"],
    ["after-light", "/?group=branch", "light"],
    ["after-dark", "/?group=branch", "dark"],
  ] as const) {
    await page.goto(path)
    await theme(page, t)
    await expect(page.getByRole("link", { name: "Queue" })).toBeVisible()
    await page.mouse.move(0, 0)
    files[name] = join(dir, `${name}.png`)
    await page.screenshot({ path: files[name] })
  }
  await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
  return files
}

/** A short webm made in the browser (MediaRecorder of a canvas), when Playwright cannot record. */
async function canvasVideo(page: Page, dir: string): Promise<string | undefined> {
  const b64 = await page.evaluate(async () => {
    const c = document.createElement("canvas")
    c.width = 640
    c.height = 360
    const g = c.getContext("2d")!
    const rec = new MediaRecorder(c.captureStream(30), { mimeType: "video/webm" })
    const chunks: Blob[] = []
    rec.ondataavailable = (e) => chunks.push(e.data)
    const done = new Promise((r) => (rec.onstop = r))
    rec.start()
    const t0 = performance.now()
    await new Promise<void>((resolve) => {
      const frame = () => {
        const t = (performance.now() - t0) / 1500
        g.fillStyle = "#18181b"
        g.fillRect(0, 0, 640, 360)
        for (let i = 0; i < 6; i++) {
          g.fillStyle = i < Math.round(t * 6) ? "#6366f1" : "#3f3f46"
          g.fillRect(40, 40 + i * 48, 560 * Math.min(1, t * 1.2), 32)
        }
        if (t < 1) requestAnimationFrame(frame)
        else resolve()
      }
      frame()
    })
    rec.stop()
    await done
    const buf = new Uint8Array(await new Blob(chunks, { type: "video/webm" }).arrayBuffer())
    let s = ""
    for (const x of buf) s += String.fromCharCode(x)
    return btoa(s)
  })
  if (!b64) return undefined
  mkdirSync(dir, { recursive: true })
  const file = join(dir, "grouping.webm")
  writeFileSync(file, Buffer.from(b64, "base64"))
  return file
}

/** A short video of the queue being grouped and ungrouped (Playwright records webm). */
async function recordVideo(browser: Browser, dir: string): Promise<string | undefined> {
  let ctx: BrowserContext | undefined
  try {
    ctx = await browser.newContext({ viewport: { width: 960, height: 600 }, recordVideo: { dir, size: { width: 960, height: 600 } } })
    const p = hardened(await ctx.newPage())
    await login(p, env("PITLANE_E2E_ADMIN"))
    await p.goto("/?group=branch")
    await p.waitForTimeout(800)
    await p.goto("/")
    await p.waitForTimeout(800)
    await ctx.close()
    const webm = readdirSync(dir).find((f) => f.endsWith(".webm"))
    return webm ? join(dir, webm) : undefined
  } catch (e) {
    console.warn(`no Playwright video, making one in the page (${String(e).split("\n")[0]})`)
    await ctx?.close().catch(() => {})
    return undefined
  }
}

test("an agent asks for approval with screenshots; the owner approves on a phone; read sees no buttons", async ({ page, browser }) => {
  test.setTimeout(300_000)
  const agent = newToken("submit")
  const agentEnv = {
    PITLANE_TOKEN: agent,
    PITLANE_AGENT: "coder",
    PITLANE_SESSION: "s-queue-group",
    PITLANE_SESSION_TITLE: "Group the queue by branch",
    PITLANE_MODEL: "model-e2e",
  }
  const asAgent = (args: string[]) => pl(args, agentEnv)
  const original = pl(["project", "get", project()])
  const file = join(env("PITLANE_E2E_HOME"), "approvals-project.yaml")
  const work = mkdtempSync(join(env("PITLANE_E2E_HOME"), "approvals-"))
  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) mkdirSync(shots, { recursive: true })
  const head = fake("approvals head")
  let owner: Page | undefined
  let ownerCtx: BrowserContext | undefined
  try {
    // Pull request #52 on the stand-in GitHub; reading Work makes the server sync it.
    await setGitHub({
      prs: [{ number: 52, title: "feat: group the queue by branch", author: "dev-a", head_ref: "feat/queue-group", head_sha: head, state: "open", labels: ["ui"], updated_at: new Date().toISOString() }],
      check_runs: { [head]: [{ name: "build", status: "completed", conclusion: "success" }] },
    })
    await login(page, env("PITLANE_E2E_ADMIN"))
    const admin = { Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}` }
    await expect
      .poll(
        async () => {
          const w = await (await page.request.get(`/v1/work?project=${project()}`, { headers: admin })).json()
          return JSON.stringify(w).includes('"number":52')
        },
        { timeout: 90_000, intervals: [2_000, 5_000] },
      )
      .toBe(true)

    // The agent's evidence: real screenshots of this UI, a video, a preview link.
    const ev = await shootEvidence(page, work)
    const video = (await recordVideo(browser, join(work, "video"))) ?? (await canvasVideo(page, join(work, "canvas")))
    // The agent's token is below the project's vcs.expose (operate): it asks about its branch,
    // naming the commit its screenshots show, and never sees the pull request's data. The owner
    // sees the branch's pull request, #52.
    const pr = ["--project", project(), "--branch", "feat/queue-group"]
    asAgent(["attach", ...pr, "--image", ev["before-light"]!, "--variant", "light", "--role", "before", "--caption", "Queue"])
    asAgent(["attach", ...pr, "--image", ev["after-light"]!, "--variant", "light", "--role", "after", "--caption", "Queue grouped by branch"])
    asAgent(["attach", ...pr, "--image", ev["after-dark"]!, "--variant", "dark", "--role", "after", "--caption", "Queue grouped by branch"])
    expect(video, "a webm to attach").toBeTruthy()
    asAgent(["attach", ...pr, "--video", video!, "--caption", "Grouping and ungrouping the queue"])
    asAgent(["attach", ...pr, "--preview-url", "https://preview.example.com/pr-52", "--caption", "Preview of #52"])
    const summary = join(work, "summary.md")
    writeFileSync(
      summary,
      "Groups the queue by **branch** when `?group=branch` is set, each group headed by its latest state.\n\n" +
        "- Light and dark screenshots of the grouped queue\n- Before: the flat queue\n\nCheck the group headers on a narrow screen.",
    )
    asAgent(["request-approval", ...pr, "--head", head, "--summary-file", summary])
    // A second one, on an agent's branch: what the read login looks at.
    asAgent(["attach", "--project", project(), "--branch", "agent/empty-state", "--image", ev["after-dark"]!, "--variant", "dark", "--caption", "Empty state"])
    asAgent(["request-approval", "--project", project(), "--branch", "agent/empty-state", "--head", fake("empty state"), "--title", "Empty state for filtered queues",
      "--summary", "Shows what to do when no job matches the filters."])

    // The agent waits for the decision.
    const waited = plAsync(["approvals", ...pr, "--wait"], agentEnv)

    // Where Cloudflare Access logs people in (run.sh sets it up on ui_listen), a token-login session
    // decides nothing: the admin sees no decision buttons and sees where to decide. The API
    // refuses it.
    await page.goto("/approvals")
    await expect(page.locator('[data-approval="branch:feat/queue-group"]')).toBeVisible()
    await expect(page.locator("[data-decide-elsewhere]")).toBeVisible()
    await expect(page.locator("[data-approve]")).toHaveCount(0)
    const refused = await decideInSession(page, "branch:feat/queue-group", "approved")
    expect(refused?.status()).toBe(403)
    expect((await refused?.json()).code).toBe("person_required")

    // The owner: a person signed in through Access (operator@example.com, operate) on ui_listen.
    const team = await accessTeam()
    ownerCtx = await browser.newContext({ baseURL: env("PITLANE_E2E_UI_URL"), viewport: { width: 1440, height: 900 },
      extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("operator@example.com") } })
    owner = hardened(await ownerCtx.newPage())

    // The sidebar counts what waits.
    await owner.goto("/approvals")
    await expect(owner.locator("[data-pending-approvals]")).toHaveAttribute("data-pending-approvals", "2")
    const card = owner.locator('[data-approval="branch:feat/queue-group"]')
    await expect(card.locator("[data-title]")).toHaveText("feat: group the queue by branch")
    await expect(card.locator("[data-summary]")).toContainText("Groups the queue by branch")
    await expect(card.locator("[data-agent]")).toContainText("coder")
    const tiles = card.locator("[data-gallery] [data-attachment]")
    await expect(tiles).toHaveCount(3)
    await expect(tiles.nth(0)).toHaveAttribute("data-role", "before")
    await expect(tiles.nth(1)).toHaveAttribute("data-variant", "light")
    await expect(tiles.nth(2)).toHaveAttribute("data-variant", "dark")
    // Both roles and both themes are there, so the tags tell them apart, and a filter shows one theme.
    await expect(tiles.nth(0).locator("[data-tags]")).toHaveText("Before · Light")
    await expect(tiles.nth(2).locator("[data-tags]")).toHaveText("After · Dark")
    await card.locator("[data-variant-filter] button", { hasText: "Dark" }).click()
    await expect(tiles).toHaveCount(1)
    await card.locator("[data-variant-filter] button", { hasText: "Both" }).click()
    await expect(tiles).toHaveCount(3)
    // A lone dark screenshot: no tag says "Dark", and no filter.
    const lone = owner.locator('[data-approval="branch:agent/empty-state"]')
    await expect(lone.locator("[data-gallery] [data-attachment]")).toHaveCount(1)
    await expect(lone.locator("[data-tags]")).toHaveCount(0)
    await expect(lone.locator("[data-variant-filter]")).toHaveCount(0)
    await expect(card.locator("[data-preview]")).toContainText("preview.example.com/pr-52")
    await expect(card.locator("video")).toHaveCount(1)
    // The video seeks: its file answers Range requests.
    const vid = await card.locator("video").getAttribute("src")
    const part = await owner.request.get(vid!, { headers: { Range: "bytes=0-3" } })
    expect(part.status()).toBe(206)
    expect(part.headers()["content-type"]).toBe("video/webm")
    // The Work page puts it first.
    await owner.goto(`/work?project=${project()}`)
    await expect(owner.locator('[data-approvals-lane] [data-approval-row="branch:feat/queue-group"]')).toBeVisible()
    if (shots) {
      for (const t of ["dark", "light"] as const) {
        await theme(owner, t)
        await expect(owner.locator("[data-approvals-lane]")).toBeVisible()
        await owner.mouse.move(0, 0)
        await owner.screenshot({ path: `${shots}/work-lane-${t}-1440.png` })
        await owner.goto("/approvals")
        await expect(card.locator("[data-gallery] img").first()).toBeVisible()
        await owner.waitForFunction(() => Array.from(document.querySelectorAll("[data-gallery] img")).every((i) => (i as HTMLImageElement).complete))
        await owner.screenshot({ path: `${shots}/approvals-${t}-1440.png` })
        await card.evaluate((el) => el.scrollIntoView({ block: "start" }))
        await owner.waitForFunction((sel) => Array.from(document.querySelectorAll(`${sel} [data-gallery] img`)).every((i) => (i as HTMLImageElement).complete && (i as HTMLImageElement).naturalWidth > 0), '[data-approval="branch:feat/queue-group"]')
        await owner.waitForTimeout(300) // the loaded images replace their placeholders
        await owner.screenshot({ path: `${shots}/approvals-pr-${t}-1440.png` })
        await owner.goto(`/work?project=${project()}`)
      }
      await owner.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }

    // The owner on a phone: one card per approval, the contact sheet, a lightbox with a filmstrip, sticky buttons.
    await owner.setViewportSize({ width: 390, height: 844 })
    await owner.goto("/approvals")
    await expect(card).toBeVisible()
    expect(await owner.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await expect(card.locator("[data-approve]")).toBeVisible()
    if (shots) {
      for (const t of ["dark", "light"] as const) {
        await theme(owner, t)
        await expect(card.locator("[data-gallery] img").first()).toBeVisible()
        await owner.waitForFunction(() => Array.from(document.querySelectorAll("[data-gallery] img")).every((i) => (i as HTMLImageElement).complete))
        await owner.screenshot({ path: `${shots}/approvals-${t}-390.png` })
        await card.evaluate((el) => el.scrollIntoView({ block: "start" }))
        await owner.waitForFunction((sel) => Array.from(document.querySelectorAll(`${sel} [data-gallery] img`)).every((i) => (i as HTMLImageElement).complete && (i as HTMLImageElement).naturalWidth > 0), '[data-approval="branch:feat/queue-group"]')
        await owner.waitForTimeout(300)
        await owner.screenshot({ path: `${shots}/approvals-pr-${t}-390.png` })
      }
    }
    await tiles.nth(0).getByRole("button", { name: /^Enlarge/ }).click()
    const box = owner.locator("[data-lightbox]")
    await expect(box.locator("[data-lightbox-count]")).toHaveText("1 / 3")
    await owner.keyboard.press("ArrowRight")
    await expect(box.locator("[data-lightbox-count]")).toHaveText("2 / 3")
    // A swipe to the left shows the next one.
    await box.evaluate((el) => {
      const touch = (x: number) => new Touch({ identifier: 1, target: el, clientX: x, clientY: 400 })
      el.dispatchEvent(new TouchEvent("touchstart", { bubbles: true, touches: [touch(300)], changedTouches: [touch(300)] }))
      el.dispatchEvent(new TouchEvent("touchend", { bubbles: true, touches: [], changedTouches: [touch(120)] }))
    })
    await expect(box.locator("[data-lightbox-count]")).toHaveText("3 / 3")
    // The filmstrip jumps to any of them.
    await expect(box.locator("[data-filmstrip] button")).toHaveCount(3)
    await expect(box.locator("[data-filmstrip] button").nth(2)).toHaveAttribute("aria-current", "true")
    await box.locator("[data-filmstrip] button").nth(0).click()
    await expect(box.locator("[data-lightbox-count]")).toHaveText("1 / 3")
    if (shots) await owner.screenshot({ path: `${shots}/lightbox-light-390.png` })
    await owner.keyboard.press("Escape")
    await expect(box).toHaveCount(0)
    await owner.evaluate(() => localStorage.removeItem("pitlane-theme"))
    await owner.reload()

    // A read login (vcs.expose: read for a moment) sees the cards and no buttons.
    writeFileSync(file, original.replace(/^vcs:\n(\s+)/m, "vcs:\n$1expose: read\n$1"))
    pl(["project", "apply", file])
    const readCtx = await browser.newContext({ viewport: { width: 390, height: 844 } })
    const reader = hardened(await readCtx.newPage())
    await login(reader, newToken("read"))
    await reader.goto("/approvals")
    await expect(reader.locator('[data-approval="branch:agent/empty-state"]')).toContainText("Empty state for filtered queues")
    await expect(reader.locator('[data-approval="branch:feat/queue-group"] [data-gallery] [data-attachment]')).toHaveCount(3)
    await expect(reader.locator("[data-decide]")).toHaveCount(0)
    await expect(reader.locator("[data-approve]")).toHaveCount(0)
    await expect(reader.getByRole("button", { name: "Withdraw" })).toHaveCount(0)
    await expect(reader.getByText("Deciding needs the operate scope")).toBeVisible()
    await readCtx.close()
    pl(["project", "apply", writeTemp(file, original)])

    // The owner approves from the sticky bar; the agent's wait ends with 0.
    await card.locator("[data-approve]").click()
    await expect(owner.getByText("Approved #52")).toBeVisible()
    await expect(card).toHaveCount(0)
    const res = await waited
    expect(res.code, res.out).toBe(0)
    expect(res.out).toContain("approved by")

    // The other one: changes requested, which needs a comment.
    const other = owner.locator('[data-approval="branch:agent/empty-state"]')
    await other.getByRole("button", { name: "Request changes" }).click()
    await expect(other.locator("[data-send-changes]")).toBeDisabled()
    await other.getByLabel("What should change").fill("Say which filter hid the jobs, and offer to clear it.")
    await other.locator("[data-send-changes]").click()
    await expect(owner.getByText("Asked for changes on")).toBeVisible()
    await owner.goto("/approvals?tab=decided")
    const decided = owner.locator('[data-approval="branch:feat/queue-group"]')
    await expect(decided.locator("[data-decision]")).toHaveAttribute("data-decision", "approved")
    await expect(owner.locator('[data-approval="branch:agent/empty-state"] [data-decision]')).toContainText("offer to clear it")
    await decided.locator("[data-history-toggle]").click()
    await expect(decided.locator("[data-history] [data-entry]")).toHaveCount(2)
    if (shots) {
      for (const t of ["dark", "light"] as const) {
        for (const width of [1440, 390]) {
          await owner.setViewportSize({ width, height: width === 390 ? 844 : 900 })
          await theme(owner, t)
          await expect(decided).toBeVisible()
          await owner.screenshot({ path: `${shots}/decided-${t}-${width}.png`, fullPage: width === 390 })
        }
      }
      await owner.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }

    // A request at an old commit is only in All and offers no decision.
    const stale = owner.locator('[data-approval="pr:52"]')
    const flags = ["--project", project(), "--pr", "52"]
    pl(["request-approval", ...flags, "--head", fake("old head"), "--summary", "Old preview"])
    try {
      await owner.goto("/approvals")
      await expect(owner.getByText("Nothing waits for approval")).toBeVisible()
      await expect(stale).toHaveCount(0)
      await owner.getByRole("tab", { name: "All", exact: true }).click()
      await expect(stale).toContainText("Pending (stale)")
      await expect(stale.locator("[data-decide]")).toHaveCount(0)
    } finally {
      pl(["approvals", "withdraw", ...flags])
    }
  } finally {
    // Leave the project as run.sh made it, and nothing pending (the other specs' read login
    // must not see Work, and their Work view has no approvals lane).
    pl(["project", "apply", writeTemp(file, original)])
    for (const subject of ["branch:feat/queue-group", "branch:agent/empty-state"]) {
      const res = owner && (await decideInSession(owner, subject, "changes_requested", "e2e cleanup"))
      if (res && !res.ok()) throw new Error(`cleanup of ${subject}: ${res.status()} ${await res.text()}`)
    }
    await ownerCtx?.close()
    await closeAccessTeam()
  }
})

/** Decides subject's pending approval through the page's web session, naming what it shows (as
 * the UI does); undefined when it is not pending. */
async function decideInSession(page: Page, subject: string, decision: "approved" | "changes_requested", comment?: string) {
  const path = `/v1/projects/${project()}/approvals/${encodeURIComponent(subject)}`
  const a = await page.request.get(path)
  if (!a.ok()) return undefined
  const ap = (await a.json()) as { state: string; request: number; evidence: number; head_sha?: string }
  if (ap.state !== "pending") return undefined
  return sessionPost(page, `${path}/decide`, { decision, comment, request: ap.request, evidence: ap.evidence, head_sha: ap.head_sha })
}

function writeTemp(file: string, content: string): string {
  writeFileSync(file, content)
  return file
}

test("an admin withdraws a request without deciding it and keeps its evidence", async ({ page, browser }) => {
  const agent = { PITLANE_TOKEN: newToken("operate") }
  const subject = ["--project", project(), "--pr", "763"]
  pl(["attach", ...subject, "--preview-url", "https://preview.example.com/pr-763"], agent)
  pl(["request-approval", ...subject, "--summary", "Review the new layout"], agent)
  const operator = await browser.newPage()
  try {
    await login(operator, agent.PITLANE_TOKEN)
    await operator.goto("/approvals")
    const other = operator.locator('[data-approval="pr:763"]')
    await expect(other).toBeVisible()
    await expect(other.getByRole("button", { name: "Withdraw" })).toHaveCount(0)

    await login(page, env("PITLANE_E2E_ADMIN"))
    await page.goto("/approvals")
    const card = page.locator('[data-approval="pr:763"]')
    await card.getByRole("button", { name: "Withdraw" }).click()
    const dialog = page.getByRole("dialog")
    await dialog.getByLabel("Reason").fill("Waiting for a new preview")
    await dialog.getByRole("button", { name: "Withdraw" }).click()
    await expect(card).toHaveCount(0)
    await expect(other).toHaveCount(0)
    await page.getByRole("tab", { name: "All", exact: true }).click()
    await expect(card).toHaveAttribute("data-state", "draft")
    await expect(card.locator("[data-decision]")).toHaveCount(0)
    await expect(card.locator('a[href="https://preview.example.com/pr-763"]')).toBeVisible()
    await card.locator("[data-history-toggle]").click()
    await expect(card.locator("[data-history]")).toContainText("withdrew the request")
    await expect(card.locator("[data-history]")).toContainText("Waiting for a new preview")
  } finally {
    await operator.close()
  }
})
