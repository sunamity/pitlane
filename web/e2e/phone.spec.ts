import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import type { BrowserContext, Page } from "@playwright/test"
import { accessTeam, closeAccessTeam } from "./access"
import { expect, hardened, test } from "./fixtures"
import { env, jobId, login, pl, sessionPost } from "./pitlane"

// Every page at phone width (360 and 390 wide), with long content seeded: a 200-character title
// with a long unbroken word, a description with a long URL, long inline code, a wide table and a
// fenced code block, a long email as assignee and author, an imported issue, a long branch and job
// title, and approvals pending and decided. Nothing may scroll the page sideways: only code
// blocks, tables, the board and the log scroll inside their own box.

const project = () => env("PITLANE_E2E_PROJECT")
const admin = () => ({ Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}`, "Content-Type": "application/json" })
const ago = (h: number) => new Date(Date.now() - h * 3600_000).toISOString()

const WORD = "ReconnectBackoffControllerFactoryForTheWebAppDashboardWithoutAnyBreakOpportunity"
const TITLE = `Dashboard: ${WORD} keeps the websocket open after the session token is refreshed, and the retry loop never gives up on a closed tab`
  .padEnd(200, " and more")
  .slice(0, 200)
const EMAIL = "dev-a.with-a-rather-long-mailbox-name-for-the-web-app-team@example.com"
const URL_LONG = "https://docs.example.com/example-org/web-app/guides/reconnect-backoff/configuration-reference-for-the-dashboard-websocket-client?section=retry-limits&version=latest"
const CODE_LONG = "WEB_APP_DASHBOARD_RECONNECT_BACKOFF_CONTROLLER_MAXIMUM_RETRY_INTERVAL_MILLISECONDS=30000"
const BRANCH = "agent/web-app-dashboard-reconnect-backoff-controller-keeps-the-socket-open"
const BODY = [
  `The dashboard reconnects in a tight loop once the token is refreshed. See ${URL_LONG} for the knobs.`,
  `Set \`${CODE_LONG}\` and reload; the ${WORD} still retries every 200ms.`,
  "## Steps",
  `1. Open the dashboard of example-org/web-app and follow [the reference](${URL_LONG}).`,
  `2. Refresh the token: \`${CODE_LONG}\` is ignored.`,
  `3. Watch the network tab: ${WORD}.`,
  "",
  "| Setting | Default | Minimum | Maximum | Unit | Applies to | Notes |",
  "| --- | --- | --- | --- | --- | --- | --- |",
  `| retry_interval | 200 | 100 | 30000 | milliseconds | websocket and server-sent events | ${WORD} |`,
  "| retry_limit | unlimited | 1 | 1000 | attempts | every client of the dashboard | none |",
  "",
  "```",
  `2026-01-15T10:20:00Z dashboard reconnect attempt=412 interval=200ms url=wss://web-app.example.com/v1/dashboard/stream?token=redacted&cursor=${WORD}`,
  "2026-01-15T10:20:00Z dashboard reconnect attempt=413 interval=200ms",
  "```",
  "",
  `Reported by ${EMAIL}.`,
].join("\n")

const WIDTHS = [360, 390] as const
/** A job in one of these states has ended (FINAL_STATES in web/src/lib/api/types.ts). */
const FINAL = ["passed", "failed", "cancelled", "withdrawn", "lost", "error"]

async function theme(page: Page, t: "light" | "dark") {
  await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), t)
  await page.reload()
}

/** Waits until the page is still: fonts and the images in the window loaded (a lazy one outside it
 * never loads until scrolled to), no skeleton left, and no animation running but the endless ones
 * (live dots, pulses). */
async function settled(page: Page) {
  await page.mouse.move(0, 0)
  await page.waitForFunction(
    () =>
      document.fonts.status === "loaded" &&
      !document.querySelector('[data-slot="skeleton"]') &&
      Array.from(document.images).every((i) => {
        const r = i.getBoundingClientRect()
        return i.complete || r.top > window.innerHeight || r.left > window.innerWidth
      }) &&
      document.getAnimations().every((a) => a.playState !== "running" || a.effect?.getTiming().iterations === Infinity),
    undefined,
    { timeout: 20_000 },
  )
}

/** What scrolls sideways that should not: the page itself, any box that scrolls on x (other than
 * code blocks and the boxes marked data-scroll-x), and a dialog wider than the window. */
function sideways(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const out: string[] = []
    const name = (el: Element) => `${el.tagName.toLowerCase()}${el.id ? `#${el.id}` : ""}.${String(el.className).split(" ").slice(0, 4).join(".")}`
    const doc = document.scrollingElement!
    if (doc.scrollWidth > window.innerWidth) out.push(`the page: ${doc.scrollWidth} > ${window.innerWidth}`)
    for (const el of Array.from(document.querySelectorAll<HTMLElement>("body *"))) {
      const ox = getComputedStyle(el).overflowX
      if (ox !== "auto" && ox !== "scroll") continue
      if (el.closest("pre, [data-scroll-x]")) continue
      if (el.scrollWidth > el.clientWidth + 1) out.push(`${name(el)}: ${el.scrollWidth} > ${el.clientWidth}`)
    }
    // A dialog is fixed, so nothing in it scrolls the page: text running out of it is just cut off.
    const clips = (el: Element, root: Element) => {
      for (let a = el.parentElement; a && a !== root; a = a.parentElement) if (getComputedStyle(a).overflowX !== "visible") return true
      return false
    }
    for (const dialog of Array.from(document.querySelectorAll('[role="dialog"], [role="alertdialog"]'))) {
      const r = dialog.getBoundingClientRect()
      if (r.left < -1 || r.right > window.innerWidth + 1) out.push(`${name(dialog)}: ${Math.round(r.left)}..${Math.round(r.right)}`)
      for (const el of Array.from(dialog.querySelectorAll<HTMLElement>("*"))) {
        if (el.matches("input, textarea") || getComputedStyle(el).overflowX !== "visible" || el.clientWidth === 0 || clips(el, dialog)) continue
        if (el.scrollWidth > el.clientWidth + 1) out.push(`${name(el)} in a dialog: ${el.scrollWidth} > ${el.clientWidth}`)
      }
    }
    return out
  })
}


function newToken(scope: string, name: string): string {
  const out = pl(["token", "create", name, "--scope", scope])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  return token
}

async function setGitHub(state: object) {
  const res = await fetch(`${env("PITLANE_E2E_GITHUB_URL")}/_fake/state`, { method: "POST", body: JSON.stringify(state) })
  if (res.status !== 204) throw new Error(`fake GitHub: ${res.status}`)
}

async function importIssue(id: string, i: Record<string, unknown>): Promise<{ key: string }> {
  const res = await fetch(`${env("PITLANE_E2E_URL")}/v1/projects/${project()}/issues/import`, {
    method: "POST",
    headers: admin(),
    body: JSON.stringify({ created_by: EMAIL, ...i, external: { system: "linear", id, url: `https://tracker.example.com/example-org/issue/${id}` } }),
  })
  if (!res.ok) throw new Error(`import ${id}: ${res.status} ${await res.text()}`)
  return ((await res.json()) as { issue: { key: string } }).issue
}

/** Decides subject's pending approval through the page's session; with marks, a long one (a box)
 * and an arrow on each of its screenshots. */
async function decideInSession(page: Page, subject: string, decision: "approved" | "changes_requested", comment?: string, withMarks = false) {
  const path = `/v1/projects/${project()}/approvals/${encodeURIComponent(subject)}`
  const a = await page.request.get(path)
  if (!a.ok()) return undefined
  const ap = (await a.json()) as { state: string; request: number; evidence: number; head_sha?: string; attachments: { id: string; kind: string; url?: string }[] }
  if (ap.state !== "pending") return undefined
  const marks = withMarks
    ? ap.attachments
        .filter((x) => x.kind === "image" && !x.url)
        .flatMap((x) => [
          { attachment: x.id, x: 0.02, y: 0.01, w: 0.6, h: 0.2, text: `${WORD}: ${URL_LONG}` },
          { attachment: x.id, shape: "arrow", points: [[0.9, 0.9], [0.7, 0.6]], text: TITLE },
        ])
    : undefined
  return sessionPost(page, `${path}/decide`, { decision, comment, request: ap.request, evidence: ap.evidence, head_sha: ap.head_sha, marks })
}

/** Opens the first screenshot of subject's card for marking and draws a box on it with the mouse,
 * with a long comment. */
async function drawMark(p: Page, subject: string) {
  const card = p.locator(`[data-approval="${subject}"]`)
  await card.locator("[data-mark-open]").first().click()
  const surface = card.locator("[data-marker] [data-mark-surface]")
  await expect(surface).toBeVisible()
  await surface.scrollIntoViewIfNeeded() // the mouse moves in the viewport
  const b = (await surface.boundingBox())!
  await p.mouse.move(b.x + b.width * 0.2, b.y + b.height * 0.2)
  await p.mouse.down()
  await p.mouse.move(b.x + b.width * 0.7, b.y + b.height * 0.5, { steps: 4 })
  await p.mouse.up()
  await expect(card.locator("[data-mark-editor] textarea")).toBeFocused()
  await card.locator("[data-mark-editor] textarea").fill(`${WORD} ${URL_LONG}`)
  await card.locator("[data-mark-save]").click()
  await expect(card.locator('[data-marker] [data-mark="1"] [data-mark-text]')).toContainText(WORD)
}

interface Stop {
  name: string
  path: string
  /** Shown once the page has its content. */
  ready: (p: Page) => ReturnType<Page["locator"]>
  /** Opens something on the page (a dialog, the lightbox) after it is ready. */
  open?: (p: Page) => Promise<void>
  owner?: boolean
  loggedOut?: boolean
  /** Also shot in a tall window: the page scrolls inside the shell, so this shows all of it. */
  tall?: boolean
  /** Also shot at a desktop width, to see that the phone fixes left it as it was. */
  desktop?: boolean
  /** Also shot at these phone widths. */
  widths?: number[]
}

/** Checks one page at one width. A failure is recorded under the page's name and width, and the
 * next page is checked all the same. */
async function check(p: Page, s: Stop, width: number) {
  const label = `${s.name} at ${width}px`
  await test.step(label, async () => {
    await p.setViewportSize({ width, height: 844 })
    try {
      await p.goto(s.path)
      await expect(s.ready(p)).toBeVisible()
      await settled(p)
      if (s.open) {
        await s.open(p)
        await settled(p)
      }
    } catch (e) {
      expect.soft(String(e).split("\n")[0], `${label}: the page shows its content`).toBe("")
      return
    }
    expect.soft(await sideways(p), `${label}: nothing scrolls sideways`).toEqual([])
  })
}

test("phone width: every page fits 360 and 390 wide with long content, light and dark", async ({ page, browser }) => {
  const shots = process.env.PITLANE_E2E_SHOTS
  test.setTimeout(shots ? 1_200_000 : 600_000)
  if (shots) mkdirSync(shots, { recursive: true })
  const work = mkdtempSync(join(env("PITLANE_E2E_HOME"), "phone-"))
  const stamp = Date.now().toString(36).slice(-5)
  // Unique per run: a retry on the same server must not ask about another token's approval.
  const branch = `${BRANCH}-${stamp}`
  const agent = newToken("submit", `coder-phone-${stamp}-with-a-long-token-name-for-the-web-app-team`)
  const agentEnv = {
    PITLANE_TOKEN: agent,
    PITLANE_AGENT: "coder",
    PITLANE_SESSION: `s-phone-${stamp}`,
    PITLANE_SESSION_TITLE: `Fix the ${WORD} on the dashboard`,
    PITLANE_MODEL: "model-e2e",
    PITLANE_LINK: `https://agents.example.com/sessions/${WORD}`,
  }
  const asAgent = (args: string[]) => pl(args, agentEnv)
  const jobs: string[] = []
  const subjects = [`branch:${branch}`, `branch:${branch}-decided`]
  let ownerCtx: BrowserContext | undefined
  let owner: Page | undefined
  const head = "c0ffee".padEnd(40, "1")

  try {
    // ---- seed ----
    const long = await importIssue("WEB-12", {
      title: TITLE,
      body: BODY,
      status: "in_review",
      priority: "medium",
      labels: ["bug", "ui", "api", "perf", "a-label-with-a-long-name-for-the-dashboard"],
      assignee: { kind: "person", name: EMAIL },
      created_at: ago(50),
      updated_at: ago(3),
      comments: [{ external_id: "c-1", by: EMAIL, at: ago(4), body: `Still loops: \`${CODE_LONG}\`, see ${URL_LONG}.` }],
    })
    await importIssue("WEB-13", { title: `${WORD} on the board`, status: "todo", priority: "high", labels: ["ui"], assignee: { kind: "person", name: EMAIL }, created_at: ago(20), updated_at: ago(1) })
    await setGitHub({
      prs: [{ number: 71, title: `feat: ${WORD} with a capped retry interval for the dashboard socket`, author: "dev-a", head_ref: branch, head_sha: head, state: "open", labels: ["ui", "a-label-with-a-long-name"], updated_at: ago(1) }],
      check_runs: { [head]: [{ name: "build-and-test-the-web-app-dashboard-on-every-platform", status: "completed", conclusion: "success" }] },
    })
    // Jobs: a finished one with a long log line, and one that keeps running (the queue's live row).
    writeFileSync(`${env("PITLANE_E2E_REPO")}/submission.txt`, `phone ${stamp}\n`)
    const done = jobId(asAgent(["run", "--project", project(), "--scope", "run", "--title", `unit: ${WORD} retries`, "--description", BODY, "--label", `branch=${branch}`, "--issue", long.key, "--detach", "--", "sh", "-c", `echo ${URL_LONG}; echo ${CODE_LONG}${WORD}`]))
    jobs.push(done)
    writeFileSync(`${env("PITLANE_E2E_REPO")}/submission.txt`, `phone running ${stamp}\n`)
    jobs.push(jobId(asAgent(["run", "--project", project(), "--scope", "stream", "--title", `e2e: ${WORD} on a phone`, "--label", `branch=${branch}`, "--detach"])))

    // Approvals: one pending, one decided, with screenshots of this UI as evidence.
    await login(page, env("PITLANE_E2E_ADMIN"))
    await page.setViewportSize({ width: 390, height: 844 })
    const ev: string[] = []
    for (const [n, path, shown] of [["issues", "/issues", `[data-issue="${long.key}"]`], ["queue", "/", `[data-job-id="${done}"]`]] as const) {
      await page.goto(path)
      await expect(page.locator(shown)).toBeVisible()
      await settled(page)
      ev.push(join(work, `${n}.png`))
      await page.screenshot({ path: ev[ev.length - 1] })
    }
    const summary = join(work, "summary.md")
    writeFileSync(summary, `${BODY}\n\nCheck ${URL_LONG} on a phone.`)
    for (const [i, b] of [branch, `${branch}-decided`].entries()) {
      const at = ["--project", project(), "--branch", b]
      asAgent(["attach", ...at, "--image", ev[0]!, "--variant", "light", "--role", "before", "--caption", `Before: ${WORD}`])
      asAgent(["attach", ...at, "--image", ev[1]!, "--variant", "dark", "--role", "after", "--caption", "After"])
      asAgent(["attach", ...at, "--preview-url", URL_LONG, "--caption", `Preview of ${WORD}`])
      asAgent(["request-approval", ...at, "--head", head.replace(/1$/, String(i)), "--title", TITLE, "--summary-file", summary])
    }
    const team = await accessTeam()
    ownerCtx = await browser.newContext({ baseURL: env("PITLANE_E2E_UI_URL"), viewport: { width: 390, height: 844 }, extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("operator@example.com") } })
    owner = hardened(await ownerCtx.newPage())
    await owner.goto("/approvals")
    const decided = await decideInSession(owner, subjects[1]!, "changes_requested", `Cap the interval: \`${CODE_LONG}\`. ${URL_LONG}`, true)
    expect(decided?.ok(), "decided").toBe(true)
    await expect.poll(async () => JSON.stringify(await (await fetch(`${env("PITLANE_E2E_URL")}/v1/work?project=${project()}`, { headers: admin() })).json()).includes('"number":71'), { timeout: 90_000, intervals: [2_000, 5_000] }).toBe(true)

    // ---- every page ----
    const stops: Stop[] = [
      { name: "issue", path: `/issues/${long.key}`, ready: (p) => p.locator("[data-issue-fields]"), tall: true, desktop: true, widths: [360] },
      { name: "issues-list", path: "/issues", ready: (p) => p.locator(`[data-issue="${long.key}"]`) },
      { name: "issues-board", path: "/issues?view=board", ready: (p) => p.locator(`[data-issue-card="${long.key}"]`) },
      {
        name: "new-issue",
        path: "/issues",
        ready: (p) => p.locator(`[data-issue="${long.key}"]`),
        open: async (p) => {
          await p.locator("[data-new-issue-button]").click()
          await p.locator("[data-new-issue-title]").fill(TITLE)
          await expect(p.locator("[data-new-issue]")).toBeVisible()
        },
      },
      { name: "approvals", path: "/approvals", ready: (p) => p.locator(`[data-approval="${subjects[0]}"] [data-gallery] img`).first(), owner: true, tall: true, desktop: true },
      {
        name: "approvals-lightbox",
        path: "/approvals",
        ready: (p) => p.locator(`[data-approval="${subjects[0]}"] [data-gallery] img`).first(),
        owner: true,
        open: async (p) => {
          await p.locator(`[data-approval="${subjects[0]}"] [data-gallery] [data-attachment] button`).first().click()
          await expect(p.locator("[data-lightbox-count]")).toBeVisible()
        },
      },
      {
        name: "approvals-marking",
        path: "/approvals",
        ready: (p) => p.locator(`[data-approval="${subjects[0]}"] [data-gallery] img`).first(),
        owner: true,
        tall: true,
        open: (p) => drawMark(p, subjects[0]!),
      },
      { name: "approvals-decided", path: "/approvals?tab=decided", ready: (p) => p.locator(`[data-approval="${subjects[1]}"] [data-marks-view] img`).first(), owner: true, tall: true },
      { name: "work", path: `/work?project=${project()}`, ready: (p) => p.getByText(WORD, { exact: false }).first() },
      { name: "queue", path: "/", ready: (p) => p.locator(`[data-job-id="${done}"]`) },
      { name: "job", path: `/jobs/${done}`, ready: (p) => p.getByLabel("Job log"), desktop: true },
      {
        name: "job-details",
        path: `/jobs/${done}`,
        ready: (p) => p.getByLabel("Job log"),
        tall: true,
        open: async (p) => {
          await p.getByRole("tab", { name: "Details" }).click()
          await expect(p.getByRole("tabpanel")).toBeVisible()
        },
      },
      { name: "agents", path: "/agents", ready: (p) => p.locator(`[data-agent-session*="s-phone-${stamp}"]`), desktop: true, widths: [360, 450] },
      { name: "machines", path: "/machines", ready: (p) => p.getByText(env("PITLANE_E2E_MACHINE"), { exact: true }).first() },
      {
        name: "add-machine",
        path: "/machines",
        ready: (p) => p.getByText(env("PITLANE_E2E_MACHINE"), { exact: true }).first(),
        tall: true,
        open: async (p) => {
          await p.getByRole("button", { name: "Add machine" }).click()
          await p.getByRole("button", { name: "Create join code" }).click()
          await expect(p.getByRole("region", { name: "Agent prompt" })).toBeVisible()
          // Open the other commands too, so their long lines are checked for sideways scroll.
          await p.getByText("Other ways to join").click()
          await expect(p.locator("[data-invite-other]")).toContainText("pitlane machine join")
        },
      },
      { name: "projects", path: "/projects", ready: (p) => p.getByText(project(), { exact: true }).first() },
      { name: "project", path: `/projects/${project()}`, ready: (p) => p.getByRole("cell", { name: "stream", exact: true }) },
      {
        name: "project-history",
        path: `/projects/${project()}`,
        ready: (p) => p.getByRole("cell", { name: "stream", exact: true }),
        open: async (p) => {
          await p.getByRole("tab", { name: /History/ }).click()
          await expect(p.getByRole("tabpanel")).toBeVisible()
        },
      },
      {
        name: "project-editor",
        path: `/projects/${project()}`,
        ready: (p) => p.getByRole("cell", { name: "stream", exact: true }),
        open: async (p) => {
          await p.getByRole("tab", { name: "Edit" }).click()
          await expect(p.locator("textarea").first()).toBeVisible()
        },
      },
      { name: "images", path: "/images", ready: (p) => p.getByRole("heading", { level: 1 }).first() },
      { name: "profiles", path: "/profiles", ready: (p) => p.getByRole("heading", { level: 1 }).first() },
      { name: "events", path: "/events", ready: (p) => p.getByRole("heading", { level: 1 }).first(), desktop: true },
      { name: "settings", path: "/settings", ready: (p) => p.getByRole("heading", { level: 1 }).first() },
      { name: "tokens", path: "/tokens", ready: (p) => p.getByText(`coder-phone-${stamp}`, { exact: false }).first() },
      { name: "usage", path: "/usage", ready: (p) => p.getByRole("heading", { level: 1 }).first() },
      { name: "login", path: "/login", ready: (p) => p.getByPlaceholder("plt_…"), loggedOut: true },
    ]
    const anon = await browser.newContext({ viewport: { width: 390, height: 844 } })
    const guest = hardened(await anon.newPage())
    for (const s of stops) for (const width of WIDTHS) await check(s.loggedOut ? guest : s.owner ? owner : page, s, width)

    // The issue page: the title wraps, the fields read in one column, Updated has a value.
    await page.setViewportSize({ width: 360, height: 844 })
    await page.goto(`/issues/${long.key}`)
    await expect(page.locator("[data-issue-fields]")).toBeVisible()
    const title = await page.locator("[data-issue-title]").boundingBox()
    expect(title!.x + title!.width).toBeLessThanOrEqual(360)
    const updated = page.locator('[data-issue-meta="updated"] dd')
    await expect(updated).toHaveText(/\S/)
    const box = await updated.boundingBox()
    expect(box!.x + box!.width, "Updated is on screen").toBeLessThanOrEqual(360)
    await expect(page.locator('[data-issue-meta="imported"] dd')).toContainText("linear WEB-12")
    // The code block and the table scroll sideways with the keyboard too.
    for (const name of ["Code block", "Table"]) {
      const scroller = page.locator("[data-issue-body]").getByRole("region", { name })
      await scroller.focus()
      await page.keyboard.press("ArrowRight")
      await expect.poll(() => scroller.evaluate((el) => el.scrollLeft), `${name} scrolls with the arrow keys`).toBeGreaterThan(0)
    }

    // Screenshots: every page at 390 in light and dark, some at other phone widths too, the long
    // pages in a tall window as well, and a few at a desktop width.
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        for (const s of stops) {
          const p = s.loggedOut ? guest : s.owner ? owner : page
          const sizes = [[390, 844], ...(s.widths ?? []).map((w) => [w, 844] as const), ...(s.tall ? [[390, 2600]] : []), ...(s.desktop ? [[1440, 900]] : [])] as const
          for (const [width, height] of sizes) {
            await p.setViewportSize({ width, height })
            await p.goto(s.path)
            await theme(p, t)
            await expect(s.ready(p)).toBeVisible()
            await settled(p)
            if (s.open) {
              await s.open(p)
              await settled(p)
            }
            await p.screenshot({ path: `${shots}/${s.name}-${t}-${width}${height > 2000 ? "-tall" : ""}.png` })
          }
        }
      }
      for (const p of [page, owner, guest]) await p.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }
    await anon.close()
  } finally {
    // Leave nothing running, pending or open for the specs after this one. What cannot be cleaned
    // up fails the test (softly, so an earlier failure still shows first).
    const problems: string[] = []
    const failed = (what: string, e: unknown) => problems.push(`${what}: ${String(e).split("\n")[0]}`)
    for (const id of jobs) {
      try {
        const j = (await (await fetch(`${env("PITLANE_E2E_URL")}/v1/jobs/${id}`, { headers: admin() })).json()) as { state: string }
        if (!FINAL.includes(j.state)) pl(["cancel", id])
      } catch (e) {
        failed(`cancel ${id}`, e)
      }
    }
    for (const subject of subjects) {
      try {
        const res = owner && (await decideInSession(owner, subject, "changes_requested", "e2e cleanup"))
        if (res && !res.ok()) failed(`decide ${subject}`, `${res.status()} ${await res.text()}`)
      } catch (e) {
        failed(`decide ${subject}`, e)
      }
    }
    const now = new Date().toISOString()
    try {
      await setGitHub({ prs: [{ number: 71, title: "feat: closed", author: "dev-a", head_ref: branch, head_sha: head, state: "closed", updated_at: now, closed_at: now }] })
      // #71 is closed (not merged): once the server has synced that, the Work view the specs
      // after this one count leaves it out.
      await expect
        .poll(async () => JSON.stringify(await (await fetch(`${env("PITLANE_E2E_URL")}/v1/work?project=${project()}`, { headers: admin() })).json()).includes('"number":71'), { timeout: 60_000, intervals: [2_000, 5_000] })
        .toBe(false)
    } catch (e) {
      failed("close #71", e)
    }
    await ownerCtx?.close()
    await closeAccessTeam()
    expect.soft(problems, "cleanup").toEqual([])
  }
})
