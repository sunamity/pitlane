import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import type { Locator, Page } from "@playwright/test"
import { expect, hardened, test } from "./fixtures"
import { env, login, pl } from "./pitlane"

// Issues against a real server: a tracker seeded through issues.import (people's issues with
// their dates) and the CLI (an agent's session works one, links its pull request and job, and
// attaches screenshots), then the list and its filters, the board (status menu, drag and drop, a
// refused change rolled back), the issue page (comment with a pasted screenshot, inline edits),
// the New issue dialog, a read login, and a phone.

const project = () => env("PITLANE_E2E_PROJECT")
const admin = () => ({ Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}`, "Content-Type": "application/json" })
const ago = (h: number) => new Date(Date.now() - h * 3600_000).toISOString()
const fake = (n: number) => n.toString(16).padStart(40, "a")

interface Seeded {
  key: string
  number: number
}

function newToken(scope: string, name = `e2e-issues-${scope}-${Date.now()}`): string {
  const out = pl(["token", "create", name, "--scope", scope])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  return token
}

async function setGitHub(state: object) {
  const res = await fetch(`${env("PITLANE_E2E_GITHUB_URL")}/_fake/state`, { method: "POST", body: JSON.stringify(state) })
  if (res.status !== 204) throw new Error(`fake GitHub: ${res.status}`)
}

/** issues.import as the admin: an issue as a tracker had it, with its author, dates and comments. */
async function importIssue(id: string, i: Record<string, unknown>): Promise<Seeded> {
  const res = await fetch(`${env("PITLANE_E2E_URL")}/v1/projects/${project()}/issues/import`, {
    method: "POST",
    headers: admin(),
    body: JSON.stringify({ external: { system: "tracker", id }, created_by: "dev-a", ...i }),
  })
  if (!res.ok) throw new Error(`import ${id}: ${res.status} ${await res.text()}`)
  const r = (await res.json()) as { issue: Seeded }
  return r.issue
}

async function getIssue(key: string) {
  const res = await fetch(`${env("PITLANE_E2E_URL")}/v1/issues/${key}`, { headers: admin() })
  return (await res.json()) as { status: string; title: string; priority: string; labels: string[] | null; attachments?: { round: number }[]; activity?: { kind: string; seq: number }[] }
}

const coder = (session: string, title: string) => ({ kind: "agent", agent: "coder", session, session_title: title })

async function theme(page: Page, t: "light" | "dark") {
  await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), t)
  await page.reload()
}

async function settled(page: Page) {
  await page.mouse.move(0, 0)
  await page.waitForFunction(() => Array.from(document.images).every((i) => i.complete))
  await page.waitForTimeout(300)
}

const row = (page: Page, key: string) => page.locator(`[data-issue="${key}"]`)
const card = (page: Page, key: string) => page.locator(`[data-issue-card="${key}"]`)
const column = (page: Page, status: string) => page.locator(`[data-column="${status}"]`)

/** The keys of the rows shown, in order. */
const keysShown = (scope: Page | Locator) => scope.locator("[data-issue]").evaluateAll((rs) => rs.map((r) => r.getAttribute("data-issue")))

test("issues: list and filters, board, issue page, new issue, read login, phone", async ({ page, browser }) => {
  test.setTimeout(420_000)
  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) mkdirSync(shots, { recursive: true })
  const work = mkdtempSync(join(env("PITLANE_E2E_HOME"), "issues-"))
  const projectFile = join(env("PITLANE_E2E_HOME"), "issues-project.yaml")
  const original = pl(["project", "get", project()])
  const agent = newToken("submit", `coder-${Date.now().toString(36).slice(-4)}`)
  const agentEnv = { PITLANE_TOKEN: agent, PITLANE_AGENT: "coder", PITLANE_SESSION: "s-log-stream", PITLANE_SESSION_TITLE: "Fix the log stream cursor" }
  const asAgent = (args: string[]) => pl(args, agentEnv)
  const head = fake(0x61)

  try {
    // ---- seed ----
    // A retry runs on the same server: the imports below put the seeded issues back as they
    // were, and the ones an earlier attempt filed here are closed first.
    const leftovers = (await (await fetch(`${env("PITLANE_E2E_URL")}/v1/issues?project=${project()}&limit=500`, { headers: admin() })).json()) as { issues: { key: string; external?: unknown }[] }
    for (const i of leftovers.issues.filter((i) => !i.external)) pl(["issue", "update", i.key, "--status", "cancelled"])
    await setGitHub({
      prs: [
        { number: 61, title: "fix: keep the log cursor per token generation", author: "dev-a", head_ref: "fix/log-stream-cursor", head_sha: head, state: "open", labels: ["bug"], updated_at: ago(1) },
      ],
      check_runs: { [head]: [{ name: "build", status: "completed", conclusion: "success" }] },
    })
    const safari = await importIssue("T-101", { title: "Login loop on Safari when the session cookie expires", status: "todo", priority: "urgent", labels: ["bug"], created_at: ago(0.2), updated_at: ago(0.2) })
    const webhooks = await importIssue("T-102", { title: "Retry failed webhook deliveries with backoff", status: "todo", priority: "medium", labels: ["api"], assignee: { kind: "person", name: "dev-a" }, created_at: ago(30), updated_at: ago(3) })
    const csv = await importIssue("T-103", { title: "CSV export times out for 50k+ rows", status: "in_progress", priority: "high", labels: ["perf"], assignee: coder("s-csv", "Stream the CSV export"), created_at: ago(26), updated_at: ago(0.7) })
    const vat = await importIssue("T-104", { title: "Usage report: CPU hours differ from the summary", status: "in_progress", priority: "medium", labels: ["billing"], assignee: { kind: "person", name: "dev-b" }, created_by: "dev-b", created_at: ago(72), updated_at: ago(24) })
    await importIssue("T-105", { title: "Dark mode contrast on the onboarding stepper", status: "in_progress", priority: "low", labels: ["ui"], assignee: coder("s-contrast", "Raise stepper contrast"), created_at: ago(80), updated_at: ago(48) })
    const sync = await importIssue("T-106", {
      title: "Log stream stops after the session token is refreshed",
      status: "in_progress",
      priority: "urgent",
      labels: ["bug", "logs"],
      assignee: coder("s-log-stream", "Fix the log stream cursor"),
      body:
        "When the session token is refreshed while a job's log is streaming, the next request reuses the old cursor and the server answers with an empty chunk. The viewer stops there.\n\n" +
        "Seen on mbp-alice and build-box since Friday.\n\n**Repro:** set `LOG_CHUNK=5`, expire the token after the second chunk, follow a job.\n\n- [ ] keep the cursor per token generation\n- [ ] a regression test that refreshes between chunks",
      created_at: ago(30),
      updated_at: ago(2),
      comments: [{ external_id: "c-1", by: "dev-a", at: ago(29), body: "The browser log shows the empty chunk right after `token refreshed`." }],
    })
    const badge = await importIssue("T-107", { title: "Team badge in the project list", status: "in_review", priority: "medium", labels: ["ui"], assignee: { kind: "person", name: "dev-b" }, created_at: ago(20), updated_at: ago(5) })
    const currency = await importIssue("T-108", { title: "Time-zone aware dates on the dashboard", status: "backlog", priority: "low", created_at: ago(150), updated_at: ago(150) })
    const cheat = await importIssue("T-109", { title: "Keyboard shortcut cheat sheet", status: "backlog", priority: "none", labels: ["docs"], created_at: ago(220), updated_at: ago(200) })
    const flaky = await importIssue("T-110", { title: "Flaky e2e: the budget dialog test times out", status: "done", priority: "high", labels: ["ci"], created_at: ago(90), updated_at: ago(40), closed_at: ago(40) })
    await importIssue("T-111", { title: "Drop the legacy CSV importer", status: "cancelled", priority: "none", created_at: ago(300), updated_at: ago(100), closed_at: ago(100) })
    pl(["issue", "link", flaky.key, "--pr", "58"])
    // A re-import keeps what changed here since, so a retry puts back what this test changes.
    pl(["issue", "update", sync.key, "--title", "Log stream stops after the session token is refreshed", "--status", "in_progress", "--priority", "urgent", "--label", "bug,logs"])
    pl(["issue", "update", webhooks.key, "--status", "todo"])
    pl(["issue", "update", cheat.key, "--status", "backlog"])

    // The agent's session on the log stream issue: moves it to review, links its pull request,
    // runs a job for it, and comments with screenshots of the fix.
    await login(page, env("PITLANE_E2E_ADMIN"))
    await page.setViewportSize({ width: 1280, height: 800 })
    const evidence: string[] = []
    for (const [name, path] of [["list", "/issues"], ["board", "/issues?view=board"]] as const) {
      await page.goto(path)
      await expect(row(page, sync.key).or(card(page, sync.key))).toBeVisible()
      await settled(page)
      evidence.push(join(work, `${name}.png`))
      await page.screenshot({ path: evidence[evidence.length - 1] })
    }
    asAgent(["issue", "update", sync.key, "--status", "in_review"])
    asAgent(["issue", "link", sync.key, "--pr", "61"])
    if (!(await getIssue(sync.key)).attachments?.some((a) => a.round === 0)) {
      asAgent(["issue", "attach", sync.key, "--image", evidence[0]!, "--caption", "Issues, grouped by status"])
      asAgent(["issue", "attach", sync.key, "--image", evidence[1]!, "--caption", "The board"])
    }
    const commented = asAgent(["issue", "comment", sync.key, "--body", "The cursor is now kept per token generation. Added a regression test that refreshes between chunks; it passes on build-box."])
    const seq = /#(\d+)/.exec(commented)?.[1]
    expect(seq, commented).toBeTruthy()
    asAgent(["issue", "attach", sync.key, "--comment", seq!, "--image", evidence[1]!, "--caption", "The board after the fix"])
    pl(["run", "--project", project(), "--scope", "run", "--title", "unit", "--issue", sync.key, "--detach", "--", "true"])
    pl(["run", "--project", project(), "--scope", "run", "--title", "e2e", "--issue", csv.key, "--detach", "--", "sh", "-c", "exit 1"])
    // Reading Work makes the server sync the stand-in GitHub.
    await expect
      .poll(async () => JSON.stringify(await (await fetch(`${env("PITLANE_E2E_URL")}/v1/work?project=${project()}`, { headers: admin() })).json()).includes('"number":61'), { timeout: 90_000, intervals: [2_000, 5_000] })
      .toBe(true)

    // ---- the list ----
    await page.goto("/issues")
    await expect(page.locator('[data-sidebar="sidebar"]').getByRole("link", { name: /Issues/ })).toBeVisible()
    await expect(row(page, sync.key)).toBeVisible()
    // Grouped furthest along first; closed issues only with the status filter.
    await expect(page.locator("[data-status-group]")).toHaveCount(4)
    expect(await page.locator("[data-status-group]").evaluateAll((gs) => gs.map((g) => g.getAttribute("data-status-group")))).toEqual(["in_review", "in_progress", "todo", "backlog"])
    await expect(row(page, flaky.key)).toHaveCount(0)
    // Within a status: urgent first.
    const inReview = await keysShown(page.locator('[data-status-group="in_review"]'))
    expect(inReview.indexOf(sync.key)).toBeLessThan(inReview.indexOf(badge.key))
    // The row: its pull request and its job, an agent's square avatar.
    await expect(row(page, sync.key).locator("[data-link-pr]")).toHaveAttribute("data-link-pr", "61")
    await expect(row(page, sync.key).locator('[data-assignee="agent"]')).toBeVisible()
    await expect(row(page, csv.key).locator("[data-link-job]")).toHaveAttribute("data-link-job", "failed", { timeout: 60_000 })
    await expect(row(page, sync.key).locator("[data-link-job]")).toHaveAttribute("data-link-job", "passed", { timeout: 60_000 })
    // A group folds.
    await page.locator('[data-group-toggle="backlog"]').click()
    await expect(row(page, currency.key)).toHaveCount(0)
    await page.locator('[data-group-toggle="backlog"]').click()
    await expect(row(page, currency.key)).toBeVisible()
    // Live: a change made elsewhere (the CLI) shows without a reload.
    pl(["issue", "update", badge.key, "--title", "Team badge in the project list and the sidebar"])
    await expect(row(page, badge.key)).toContainText("and the sidebar")
    pl(["issue", "update", badge.key, "--title", "Team badge in the project list"])
    await expect(row(page, badge.key)).not.toContainText("and the sidebar")

    // Filters, kept in the URL.
    await page.getByRole("button", { name: "Priority" }).click()
    await page.getByRole("menuitemradio", { name: "Urgent" }).click()
    await expect(page).toHaveURL(/priority=urgent/)
    await expect.poll(() => keysShown(page)).toEqual([sync.key, safari.key])
    await page.getByRole("button", { name: "Clear Priority" }).click()
    await page.goto("/issues?label=billing")
    await expect.poll(() => keysShown(page)).toEqual([vat.key])
    await page.goto("/issues?assignee=none")
    await expect.poll(() => keysShown(page)).toEqual([safari.key, currency.key, cheat.key])
    await page.goto("/issues?assignee=agent:coder")
    await expect(row(page, sync.key)).toBeVisible()
    await expect(row(page, vat.key)).toHaveCount(0)
    await page.goto("/issues")
    await expect(row(page, webhooks.key)).toBeVisible() // the page is up, and its keys with it
    await page.keyboard.press("/")
    await expect(page.getByRole("textbox", { name: "Filter issues" })).toBeFocused()
    await page.keyboard.type("webhook")
    await expect.poll(() => keysShown(page)).toEqual([webhooks.key])
    await expect(page).toHaveURL(/q=webhook/)
    await page.keyboard.press("Escape")
    await page.goto("/issues?status=closed")
    await expect(page.locator("[data-status-group]")).toHaveCount(2)
    await expect(row(page, flaky.key)).toBeVisible()
    await expect(row(page, flaky.key).locator("[data-link-pr]")).toHaveAttribute("data-link-pr", "58")
    await page.goto("/issues?status=in_progress")
    await expect.poll(() => keysShown(page)).toHaveLength(3)

    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await page.goto("/issues")
        await theme(page, t)
        await expect(row(page, sync.key)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/list-${t}-1280.png` })
        await page.goto("/issues?view=board")
        await expect(card(page, sync.key)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/board-${t}-1280.png` })
        await page.goto(`/issues/${sync.key}`)
        await expect(page.locator("[data-gallery] img").first()).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/issue-${t}-1280.png` })
        await page.setViewportSize({ width: 1280, height: 2400 })
        await settled(page)
        await page.screenshot({ path: `${shots}/issue-${t}-1280-tall.png` })
        await page.setViewportSize({ width: 1280, height: 800 })
      }
      await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }

    // ---- the board ----
    await page.goto("/issues?view=board")
    await expect(column(page, "todo").locator("[data-issue-card]")).toHaveCount(2)
    const closedNow = (await (await fetch(`${env("PITLANE_E2E_URL")}/v1/issues?project=${project()}&status=closed&limit=500`, { headers: admin() })).json()) as { issues: unknown[] }
    await expect(page.locator("[data-closed-count]")).toHaveAttribute("data-closed-count", String(closedNow.issues.length))
    // The status menu on a card (the keyboard's way): Todo → In progress.
    await card(page, webhooks.key).locator("[data-card-status]").click()
    await page.locator('[data-status-option="in_progress"]').click()
    await expect(column(page, "in_progress").locator(`[data-issue-card="${webhooks.key}"]`)).toBeVisible()
    await expect.poll(async () => (await getIssue(webhooks.key)).status).toBe("in_progress")
    // Dragging a card to another column.
    await card(page, cheat.key).dragTo(column(page, "todo"))
    await expect(column(page, "todo").locator(`[data-issue-card="${cheat.key}"]`)).toBeVisible()
    await expect.poll(async () => (await getIssue(cheat.key)).status).toBe("todo")
    // A change the server refuses goes back where it was.
    await page.route(`**/v1/issues/${currency.key}`, (r) =>
      r.request().method() === "POST" ? r.fulfill({ status: 409, contentType: "application/json", body: JSON.stringify({ code: "conflict", message: "changed since" }) }) : r.continue(),
    )
    await card(page, currency.key).locator("[data-card-status]").click()
    await page.locator('[data-status-option="todo"]').click()
    await expect(page.getByText(`${currency.key} changed since you opened it`)).toBeVisible()
    await expect(column(page, "backlog").locator(`[data-issue-card="${currency.key}"]`)).toBeVisible()
    await page.unroute(`**/v1/issues/${currency.key}`)
    expect((await getIssue(currency.key)).status).toBe("backlog")

    // ---- the issue page ----
    await card(page, sync.key).locator("a").first().click()
    await expect(page).toHaveURL(new RegExp(`/issues/${sync.key}$`))
    await expect(page.locator("[data-issue-title]")).toHaveText("Log stream stops after the session token is refreshed")
    await expect(page.locator("[data-issue-body]")).toContainText("LOG_CHUNK=5")
    // The body's screenshots, through the approvals' gallery and lightbox.
    const bodyTiles = page.locator("[data-body-attachments] [data-gallery] [data-attachment]")
    await expect(bodyTiles).toHaveCount(2)
    await bodyTiles.first().locator("button").click()
    await expect(page.locator("[data-lightbox-count]")).toHaveText("1 / 2")
    await page.keyboard.press("Escape")
    // Activity: newest last; the agent's comment carries its screenshot.
    const kinds = await page.locator("[data-activity-stream] > li").evaluateAll((ls) => ls.map((l) => l.getAttribute("data-activity")))
    expect(kinds[0]).toBe("created")
    expect(kinds).toEqual(expect.arrayContaining(["comment", "status", "linked"]))
    await expect(page.locator(`[data-activity="comment"][data-seq="${seq}"] [data-gallery] [data-attachment]`)).toHaveCount(1)
    await expect(page.locator('[data-link="pr:pr:61"]')).toContainText("#61")
    await expect(page.locator('[data-link="pr:pr:61"]')).toContainText("keep the log cursor")
    await expect(page.locator("[data-issue-links]")).toContainText("unit")

    // A copy that carries text as well as a picture of it (a spreadsheet's cells, a passage from a
    // page) pastes as text: nothing is attached, and the paste is left to the field.
    const textPasteHandled = await page.locator("[data-comment-input]").evaluate(async (el) => {
      const c = document.createElement("canvas")
      c.width = c.height = 16
      const blob = await new Promise<Blob>((r) => c.toBlob((b) => r(b!), "image/png"))
      const dt = new DataTransfer()
      dt.setData("text/plain", "region\tchunks\nmbp-alice\t12")
      dt.items.add(new File([blob], "cells.png", { type: "image/png" }))
      return el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }))
    })
    expect(textPasteHandled, "the paste is not taken over").toBe(true)
    await expect(page.locator("[data-pending-files]")).toHaveCount(0)

    // A comment with a pasted screenshot: it is uploaded to the new comment.
    await page.locator("[data-comment-input]").fill("Checked on **build-box**: the log keeps streaming after three refreshes.")
    await page.locator("[data-comment-input]").evaluate(async (el) => {
      const c = document.createElement("canvas")
      c.width = 320
      c.height = 200
      const g = c.getContext("2d")!
      g.fillStyle = "#f4f4f5"
      g.fillRect(0, 0, 320, 200)
      g.fillStyle = "#6366f1"
      g.fillRect(24, 24, 180, 18)
      const blob = await new Promise<Blob>((r) => c.toBlob((b) => r(b!), "image/png"))
      const dt = new DataTransfer()
      dt.items.add(new File([blob], "staging.png", { type: "image/png" }))
      el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }))
    })
    await expect(page.locator("[data-pending-files] img")).toHaveCount(1)
    // Its preview shows (a data: URL: the page's CSP allows no blob: images).
    await expect.poll(() => page.locator("[data-pending-files] img").evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0)
    if (shots) {
      await page.locator("[data-composer]").scrollIntoViewIfNeeded()
      await settled(page)
      await page.screenshot({ path: `${shots}/issue-comment-pending-1280.png` })
    }
    // Its first upload fails: the comment is posted, the screenshot stays, marked, and Retry
    // attaches it to that comment.
    let refused = 0
    await page.route(`**/v1/issues/${sync.key}/attachments*`, (r) =>
      refused++ === 0 ? r.fulfill({ status: 413, contentType: "application/json", body: JSON.stringify({ code: "too_large", message: "the attachment is larger than attachment_max" }) }) : r.continue(),
    )
    await page.locator("[data-send-comment]").click()
    const mine = page.locator('[data-activity="comment"]').last()
    await expect(mine.locator("[data-comment-body]")).toContainText("keeps streaming after three refreshes")
    await expect(page.locator("[data-upload-failed]")).toBeVisible()
    await expect(page.locator("[data-pending-failed]")).toHaveCount(1)
    await page.locator("[data-retry-upload]").click()
    await expect(mine.locator("[data-gallery] [data-attachment]")).toHaveCount(1)
    await expect(page.locator("[data-pending-files]")).toHaveCount(0)
    await expect(page.locator("[data-upload-failed]")).toHaveCount(0)
    await page.unroute(`**/v1/issues/${sync.key}/attachments*`)

    // An editor opened and left untouched sends nothing, even when a change arrived meanwhile:
    // it closes and shows the issue as it now is.
    let saves = 0
    const countSaves = (r: import("@playwright/test").Request) => {
      if (r.method() === "POST" && new URL(r.url()).pathname === `/v1/issues/${sync.key}`) saves++
    }
    page.on("request", countSaves)
    await page.locator("[data-issue-title]").click()
    await expect(page.locator("[data-title-input]")).toBeFocused()
    // The change arrives live (the page reads the issue again) before the editor is left.
    const arrived = page.waitForResponse((r) => r.request().method() === "GET" && new URL(r.url()).pathname === `/v1/issues/${sync.key}`)
    pl(["issue", "update", sync.key, "--title", "Log stream stops after the session token is refreshed (seen once)"])
    await arrived
    await page.locator("[data-title-input]").blur()
    await expect(page.locator("[data-title-input]")).toHaveCount(0)
    await expect(page.locator("[data-edit-conflict]")).toHaveCount(0)
    await expect(page.locator("[data-issue-title]")).toHaveText("Log stream stops after the session token is refreshed (seen once)")
    page.off("request", countSaves)
    expect(saves).toBe(0)

    // An edit names the revision it started from: a change made meanwhile (here by the CLI, which
    // arrives live) refuses the save instead of being overwritten, and Reload shows the issue as
    // it is now.
    await page.locator("[data-issue-title]").click()
    await page.locator("[data-title-input]").fill("Log stream stops after a refresh")
    pl(["issue", "update", sync.key, "--title", "Log stream stops after the session token is refreshed (seen twice)"])
    await expect.poll(async () => (await getIssue(sync.key)).title).toContain("seen twice")
    await page.keyboard.press("Enter")
    await expect(page.locator("[data-edit-conflict]")).toBeVisible()
    expect((await getIssue(sync.key)).title).toContain("seen twice")
    await page.locator("[data-edit-reload]").click()
    await expect(page.locator("[data-title-input]")).toHaveValue("Log stream stops after the session token is refreshed (seen twice)")
    await page.keyboard.press("Escape")

    // Inline edits: the title, the priority, a label.
    await page.locator("[data-issue-title]").click()
    await page.locator("[data-title-input]").fill("Log stream stops after the access token is refreshed")
    await page.keyboard.press("Enter")
    await expect(page.locator("[data-issue-title]")).toHaveText("Log stream stops after the access token is refreshed")
    await page.locator('[data-field="priority"]').click()
    await page.locator('[data-priority-option="high"]').click()
    await page.locator('[data-field="labels"]').click()
    await page.getByPlaceholder("Add or remove labels…").fill("regression")
    await page.keyboard.press("Enter")
    await page.keyboard.press("Escape")
    await expect.poll(async () => {
      const i = await getIssue(sync.key)
      return [i.title, i.priority, (i.labels ?? []).includes("regression")]
    }).toEqual(["Log stream stops after the access token is refreshed", "high", true])
    await expect(page.locator('[data-activity="title"]').last()).toBeVisible()

    // ---- a new issue: `c`, and the command palette ----
    await page.goto("/issues")
    await expect(row(page, sync.key)).toBeVisible()
    await page.keyboard.press("c")
    const dialog = page.locator("[data-new-issue]")
    await expect(dialog).toBeVisible()
    await dialog.locator("[data-new-issue-title]").fill("Export the dashboard as PNG")
    await dialog.locator("[data-new-issue-body]").fill("For the weekly report.")
    await dialog.locator('[data-field="priority"]').click()
    await page.locator('[data-priority-option="low"]').click()
    await dialog.locator('[data-field="labels"]').click()
    await page.getByPlaceholder("Add or remove labels…").fill("ui")
    await page.locator('[data-label-option="ui"]').click()
    if (shots) await page.screenshot({ path: `${shots}/new-issue-dialog-1280.png` })
    await page.keyboard.press("Escape")
    await dialog.locator("[data-create-issue]").click()
    await expect(dialog).toHaveCount(0)
    const created = page.locator('[data-issue]', { hasText: "Export the dashboard as PNG" })
    await expect(created).toBeVisible()
    await expect(created.locator('[data-label="ui"]')).toBeVisible()
    await page.keyboard.press("Control+k")
    await page.keyboard.type("new issue")
    await page.locator("[data-palette-new-issue]").click()
    await expect(dialog).toBeVisible()
    await dialog.locator("[data-new-issue-title]").fill("Remember the board's folded columns")
    await page.keyboard.press("Control+Enter")
    await expect(page.locator('[data-issue]', { hasText: "Remember the board's folded columns" })).toBeVisible()

    // ---- paging: small pages from the real server ----
    // The list reads a page at a time (cursor) and loads more on request.
    await page.route("**/v1/issues?*", (r) => r.continue({ url: r.request().url().replace(/limit=\d+/, "limit=3") }))
    await page.goto("/issues")
    await expect(page.locator("[data-issue]")).toHaveCount(3)
    await page.locator("[data-load-more]").click()
    await expect(page.locator("[data-issue]")).toHaveCount(6)
    await page.unroute("**/v1/issues?*")
    // The issue page shows its latest activity, and earlier entries on request (before=<seq>).
    await page.route(`**/v1/issues/${sync.key}*`, (r) => {
      const u = new URL(r.request().url())
      if (r.request().method() !== "GET" || u.pathname !== `/v1/issues/${sync.key}`) return r.continue()
      u.searchParams.set("activity_limit", "2")
      return r.continue({ url: u.toString() })
    })
    await page.goto(`/issues/${sync.key}`)
    const entries = page.locator("[data-activity-stream] > li")
    await expect(entries).toHaveCount(2)
    await page.locator("[data-earlier-activity]").click()
    await expect(entries).toHaveCount(4)
    // Three new entries push the latest window (two) past everything shown: the ones it drops
    // stay, the one between is read, and the stream has no gap.
    const seqs = () => entries.evaluateAll((ls) => ls.map((l) => Number(l.getAttribute("data-seq"))))
    const before = await seqs()
    for (const n of [1, 2, 3]) pl(["issue", "comment", sync.key, "--body", `Live note ${n}`])
    const latestSeq = Math.max(...((await getIssue(sync.key)).activity ?? []).map((e) => e.seq))
    await expect.poll(seqs).toEqual(Array.from({ length: latestSeq - before[0]! + 1 }, (_, n) => before[0]! + n))
    await expect(entries.last()).toContainText("Live note 3")
    const total = (await getIssue(sync.key)).activity?.length ?? 0
    while (await page.locator("[data-earlier-activity]").isVisible()) {
      const n = await entries.count()
      await page.locator("[data-earlier-activity]").click()
      await expect.poll(() => entries.count()).toBeGreaterThan(n)
    }
    await expect(entries).toHaveCount(total)
    await expect(entries.first()).toHaveAttribute("data-activity", "created")
    await page.unroute(`**/v1/issues/${sync.key}*`)

    // ---- a read login ----
    // Not shown under the default issues.expose (submit): it says so, with the next step.
    const readCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
    const reader = hardened(await readCtx.newPage())
    await login(reader, newToken("read"))
    await expect(reader.locator('[data-sidebar="sidebar"]').getByRole("link", { name: /Issues/ })).toHaveCount(0)
    await reader.goto(`/issues/${sync.key}`)
    await expect(reader.locator("[data-issues-hidden]")).toContainText("issues.expose: read")
    // The page explains it; no error toast besides.
    await expect(reader.locator("[data-sonner-toast]")).toHaveCount(0)
    await reader.goto("/issues")
    await expect(reader.locator("[data-issues-hidden]")).toBeVisible()
    // With issues.expose: read it reads everything and changes nothing.
    writeFileSync(projectFile, original.replace(/^issues:.*(\n[ \t]+.*)*/m, "issues: { key: WEB, expose: read }"))
    pl(["project", "apply", projectFile])
    await reader.goto("/issues?view=board")
    await expect(card(reader, sync.key)).toBeVisible()
    await expect(reader.locator("[data-new-issue-button]")).toHaveCount(0)
    await expect(reader.locator("[data-card-status]")).toHaveCount(0)
    await expect(card(reader, sync.key)).toHaveAttribute("draggable", "false")
    await reader.goto(`/issues/${sync.key}`)
    await expect(reader.locator("[data-issue-title]")).toBeVisible()
    await expect(reader.locator("[data-composer]")).toHaveCount(0)
    await expect(reader.locator('button[data-field="status"]')).toHaveCount(0)
    await reader.keyboard.press("c")
    await expect(reader.locator("[data-new-issue]")).toHaveCount(0)
    await readCtx.close()
    pl(["project", "apply", writeTemp(projectFile, original)])

    // ---- a phone ----
    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto("/issues")
    await expect(page.locator("[data-status-tabs]")).toBeVisible()
    await expect(page.locator("[data-status-group]")).toHaveCount(0)
    await expect(row(page, sync.key)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await page.locator('[data-status-tab="in_progress"]').click()
    await expect(page).toHaveURL(/status=in_progress/)
    await expect(row(page, sync.key)).toHaveCount(0)
    await expect(row(page, csv.key)).toBeVisible()
    await page.locator('[data-status-tab="open"]').click()
    await row(page, sync.key).click()
    await expect(page.locator("[data-issue-fields]")).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await page.goto("/issues")
        await theme(page, t)
        await expect(row(page, sync.key)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/list-${t}-390.png` })
        await page.goto("/issues?view=board")
        await expect(card(page, safari.key)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/board-${t}-390.png` })
        await page.goto(`/issues/${sync.key}`)
        await expect(page.locator("[data-issue-title]")).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/issue-${t}-390.png` })
        // The page scrolls inside the shell: a tall window shows all of it.
        await page.setViewportSize({ width: 390, height: 2600 })
        await settled(page)
        await page.screenshot({ path: `${shots}/issue-${t}-390-tall.png` })
        await page.setViewportSize({ width: 390, height: 844 })
      }
      await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }
  } finally {
    pl(["project", "apply", writeTemp(projectFile, original)])
    // #61 is closed (not merged), so the next sync leaves it out of the Work view the specs
    // after this one count.
    const now = new Date().toISOString()
    await setGitHub({
      prs: [{ number: 61, title: "fix: keep the log cursor per token generation", author: "dev-a", head_ref: "fix/log-stream-cursor", head_sha: head, state: "closed", updated_at: now, closed_at: now }],
    }).catch(() => {})
  }
})

function writeTemp(file: string, content: string): string {
  writeFileSync(file, content)
  return file
}
