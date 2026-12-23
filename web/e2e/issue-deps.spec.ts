import { mkdirSync } from "node:fs"
import type { Page } from "@playwright/test"
import { expect, hardened, test } from "./fixtures"
import { env, login, pl } from "./pitlane"

// Dependencies between issues against a real server: an agent records them with the CLI, then
// the issue page adds one from either side, refuses a loop, removes one by keyboard and warns on
// starting a blocked issue; the list and the board show the blocked sign; the Dependencies filter
// lists blocked and ready issues, and an issue whose last blocker is done is ready by itself; a
// touch screen shows the remove buttons. The issues are cancelled at the end.

const project = () => env("PITLANE_E2E_PROJECT")
const admin = () => ({ Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}`, "Content-Type": "application/json" })

async function getIssue(key: string) {
  const res = await fetch(`${env("PITLANE_E2E_URL")}/v1/issues/${key}`, { headers: admin() })
  return (await res.json()) as { status: string; blocked_by: { key: string }[]; blocks: { key: string }[]; blocked_by_open: number }
}

async function theme(page: Page, t: "light" | "dark") {
  await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), t)
  await page.reload()
}

async function settled(page: Page) {
  await page.mouse.move(0, 0)
  await page.waitForTimeout(300)
}

const row = (page: Page, key: string) => page.locator(`[data-issue="${key}"]`)
const card = (page: Page, key: string) => page.locator(`[data-issue-card="${key}"]`)
const dep = (page: Page, key: string) => page.locator(`[data-issue-deps] [data-dep="${key}"]`)

test("issue dependencies: both sides, a loop, keyboard removal, blocked sign, filters, ready by itself, touch", async ({ page, browser }) => {
  test.setTimeout(300_000)
  hardened(page)
  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) mkdirSync(shots, { recursive: true })
  const asAgent = (args: string[]) => pl(args, { PITLANE_AGENT: "coder", PITLANE_SESSION: "s-ledger" })
  const file = (title: string, status: string, priority: string, label: string) =>
    (JSON.parse(asAgent(["issue", "create", "--project", project(), "--title", title, "--status", status, "--priority", priority, "--label", label, "--json"])) as { key: string }).key
  const created: string[] = []

  try {
    // ---- seed: one change first, four wait for it, a release waits for those four ----
    const base = file("Move invoice totals to the new ledger schema", "in_review", "high", "ledger")
    const vat = file("Recalculate VAT on credit notes", "todo", "high", "ledger")
    const dash = file("Show ledger totals on the dashboard", "todo", "medium", "ui")
    const csv = file("Export the ledger as CSV", "todo", "medium", "api")
    const drop = file("Drop the old totals table", "todo", "low", "ledger")
    const release = file("Release 2.4", "todo", "urgent", "release")
    const old = file("Keep the old totals endpoint for a month", "todo", "low", "api")
    const long = file("Reconcile the ledger totals with the bank statements imported before the schema change, per account and month", "todo", "medium", "reconciliation-reports,schema-migration,ledger")
    created.push(base, vat, dash, csv, drop, release, old, long)
    asAgent(["issue", "block", long, "--by", base])
    for (const k of [vat, dash, csv]) asAgent(["issue", "block", k, "--by", base])
    asAgent(["issue", "block", release, "--by", vat, "--by", dash, "--by", csv, "--by", drop])
    asAgent(["issue", "block", dash, "--by", old])
    asAgent(["issue", "update", old, "--status", "cancelled"])
    expect(asAgent(["issue", "view", dash])).toContain("blocked by (1 open):")
    expect(asAgent(["issue", "ready", "--project", project()])).not.toContain(dash)

    await login(page, env("PITLANE_E2E_ADMIN"))

    // ---- the issue page: Blocks, added from the blocker's side ----
    await page.goto(`/issues/${base}`)
    const deps = page.locator("[data-issue-deps]")
    await expect(deps).toBeVisible()
    for (const k of [vat, dash, csv]) await expect(dep(page, k)).toBeVisible()
    // By keyboard, an id typed whole: the list answers first with another match on top (as WEB-10
    // would for WEB-1) and the id's own lookup later; Enter still takes the id.
    const oldIssue = await getIssue(old)
    const dropIssue = await getIssue(drop)
    await page.route((u) => u.pathname === "/v1/issues" && u.searchParams.get("q") === drop, (r) =>
      r.fulfill({ json: { issues: [oldIssue, dropIssue] } }))
    await page.route((u) => u.pathname === `/v1/issues/${drop}`, async (r) => {
      await new Promise((ok) => setTimeout(ok, 1000))
      await r.continue()
    })
    await page.locator('[data-dep-add="blocks"]').click()
    await page.getByPlaceholder("Blocks…").fill(drop)
    await expect(page.getByText("Searching…")).toBeVisible()
    await expect(page.getByText("Nothing matches")).toHaveCount(0)
    await expect(page.locator("[data-pick-issue]").first()).toHaveAttribute("data-pick-issue", drop)
    await page.keyboard.press("Enter")
    await expect(dep(page, drop)).toBeVisible()
    await page.unrouteAll()
    expect((await getIssue(old)).blocked_by).toEqual([])
    await expect.poll(async () => (await getIssue(drop)).blocked_by.map((d) => d.key)).toEqual([base])

    // A loop is refused, and the toast names it.
    await page.locator('[data-dep-add="blocked_by"]').click()
    await page.getByPlaceholder("Waits for…").fill(release)
    await page.locator(`[data-pick-issue="${release}"]`).click()
    await expect(page.locator("[data-sonner-toast]").filter({ hasText: "→" })).toBeVisible()
    expect((await getIssue(base)).blocked_by).toEqual([])

    // Removing by keyboard: the remove button takes the focus and Enter (once the picker has
    // closed and handed the focus back to its trigger).
    await expect(page.getByPlaceholder("Waits for…")).toHaveCount(0)
    await page.locator(`[data-dep-remove="${drop}"]`).focus()
    await expect(page.locator(`[data-dep-remove="${drop}"]`)).toHaveCSS("opacity", "1")
    await page.keyboard.press("Enter")
    await expect(dep(page, drop)).toHaveCount(0)
    expect((await getIssue(drop)).blocked_by).toEqual([])
    asAgent(["issue", "block", drop, "--by", base])

    // ---- a blocked issue: blocked by an open and a cancelled one; started anyway, with a warning ----
    await page.goto(`/issues/${dash}`)
    await expect(dep(page, base)).toHaveAttribute("data-dep-status", "in_review")
    await expect(dep(page, old)).toHaveAttribute("data-dep-status", "cancelled")
    await expect(dep(page, release)).toBeVisible()
    await expect(page.locator("[data-blocked-note]")).toHaveText("Blocked by 1 open issue")
    await page.locator('button[data-field="status"]').click()
    await page.locator('[data-status-option="in_progress"]').click()
    await expect(page.locator("[data-sonner-toast]").filter({ hasText: "still blocked" })).toBeVisible()
    await expect(page.locator("[data-blocked-note]")).toContainText("Started while blocked")
    if (shots) {
      await settled(page)
      await page.screenshot({ path: `${shots}/deps-started-light-1280.png` })
      await page.locator('[data-dep-add="blocked_by"]').click()
      await page.getByPlaceholder("Waits for…").fill("ledger")
      await expect(page.locator("[data-pick-issue]").first()).toBeVisible()
      await page.waitForTimeout(300)
      await page.screenshot({ path: `${shots}/deps-picker-light-1280.png` })
      await page.keyboard.press("Escape")
    }
    await expect.poll(async () => (await getIssue(dash)).status).toBe("in_progress")
    await expect(page.locator('[data-activity="blocked_by"]').first()).toBeVisible()
    asAgent(["issue", "update", dash, "--status", "todo"])

    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await page.goto(`/issues/${dash}`)
        await theme(page, t)
        await expect(dep(page, old)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/deps-issue-${t}-1280.png` })
        await page.goto(`/issues?project=${project()}`)
        await expect(row(page, release)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/deps-list-${t}-1280.png` })
        await page.goto(`/issues?project=${project()}&view=board`)
        await expect(card(page, release)).toBeVisible()
        await settled(page)
        await page.screenshot({ path: `${shots}/deps-board-${t}-1280.png` })
      }
      await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
    }

    // ---- the list and the board: the blocked sign, read by a screen reader ----
    await page.goto(`/issues?project=${project()}`)
    await expect(row(page, release).locator("[data-blocked]")).toHaveAttribute("aria-label", "Blocked by 4 open issues")
    await expect(row(page, dash).locator("[data-blocked]")).toHaveAttribute("aria-label", "Blocked by 1 open issue")
    await expect(row(page, base).locator("[data-blocked]")).toHaveCount(0)
    await page.goto(`/issues?project=${project()}&view=board`)
    await expect(card(page, release).locator("[data-blocked]")).toHaveAttribute("data-blocked", "4")
    // The board's status menu warns as the issue page does (a drag goes through the same update).
    await card(page, csv).locator("[data-card-status]").click()
    await page.locator('[data-status-option="in_progress"]').click()
    await expect(page.locator("[data-sonner-toast]").filter({ hasText: `${csv} is still blocked` })).toBeVisible()
    await expect.poll(async () => (await getIssue(csv)).status).toBe("in_progress")
    asAgent(["issue", "update", csv, "--status", "todo"])
    // Reopened straight into progress while blocked: warned too.
    asAgent(["issue", "update", drop, "--status", "done"])
    await page.goto(`/issues/${drop}`)
    await page.locator('button[data-field="status"]').click()
    await page.locator('[data-status-option="in_progress"]').click()
    await expect(page.locator("[data-sonner-toast]").filter({ hasText: `${drop} is still blocked` })).toBeVisible()
    asAgent(["issue", "update", drop, "--status", "todo"])
    // A blocker closed elsewhere: its dependent's open page drops the count without a reload.
    await page.goto(`/issues/${dash}`)
    await expect(page.locator("[data-blocked-note]")).toHaveText("Blocked by 1 open issue")
    asAgent(["issue", "update", base, "--status", "done"])
    await expect(page.locator("[data-blocked-note]")).toHaveCount(0)
    await expect(dep(page, base)).toHaveAttribute("data-dep-status", "done")
    asAgent(["issue", "update", base, "--status", "in_review"])
    await expect(page.locator("[data-blocked-note]")).toHaveText("Blocked by 1 open issue")
    if (shots) {
      await page.goto(`/issues?project=${project()}`)
      await row(page, release).locator("[data-blocked]").hover()
      await expect(page.getByRole("tooltip")).toContainText("Blocked by 4 open issues")
      await page.waitForTimeout(300)
      await page.screenshot({ path: `${shots}/deps-tooltip-light-1280.png` })
    }

    // ---- filters: blocked, ready; done makes the waiting issues ready by themselves ----
    await page.goto(`/issues?project=${project()}`)
    await page.getByRole("button", { name: "Dependencies" }).click()
    await page.locator('[data-deps-filter="blocked"]').click()
    await expect(page).toHaveURL(/deps=blocked/)
    for (const k of [vat, dash, csv, drop, release]) await expect(row(page, k)).toBeVisible()
    await expect(row(page, base)).toHaveCount(0)
    await page.goto(`/issues?project=${project()}&deps=ready`)
    await expect(page.getByRole("button", { name: /Dependencies/ }).first()).toContainText("Ready to start")
    for (const k of [vat, dash, csv, drop, release, base]) await expect(row(page, k)).toHaveCount(0)
    asAgent(["issue", "update", base, "--status", "done"])
    for (const k of [vat, dash, csv, drop]) await expect(row(page, k)).toBeVisible()
    await expect(row(page, release)).toHaveCount(0)
    expect(asAgent(["issue", "ready", "--project", project()])).toContain(vat)

    // ---- a touch screen: the remove buttons show without hover ----
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true, baseURL: env("PITLANE_E2E_URL") })
    const p = hardened(await phone.newPage())
    await login(p, env("PITLANE_E2E_ADMIN"))
    asAgent(["issue", "update", base, "--status", "in_review"])
    await p.goto(`/issues/${dash}`)
    await expect(p.locator(`[data-dep-remove="${base}"]`)).toHaveCSS("opacity", "0.6")
    if (shots) {
      await p.locator('[data-dep-add="blocks"]').click()
      await p.getByPlaceholder("Blocks…").fill("ledger")
      await expect(p.locator("[data-pick-issue]").first()).toBeVisible()
      await p.waitForTimeout(300)
      await p.screenshot({ path: `${shots}/deps-picker-light-390.png` })
      await p.keyboard.press("Escape")
    }
    // A card with a long title, three labels and the sign stays in its column.
    await p.goto(`/issues?project=${project()}&view=board`)
    const lc = card(p, long)
    await expect(lc.locator("[data-blocked]")).toBeVisible()
    const box = (await lc.boundingBox())!
    // Every piece of its metadata row, not only the sign: labels, links and the avatar wrap inside.
    const meta = lc.locator("[data-card-meta] > *")
    expect(await meta.count()).toBeGreaterThanOrEqual(4)
    for (const b of await meta.evaluateAll((els) => els.map((e) => e.getBoundingClientRect().toJSON() as DOMRect)))
      if (b.width > 0) expect(b.x + b.width).toBeLessThanOrEqual(box.x + box.width + 0.5)
    if (shots) {
      await lc.scrollIntoViewIfNeeded()
      await settled(p)
      await p.screenshot({ path: `${shots}/deps-card-long-light-390.png` })
    }
    expect(await p.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    if (shots) {
      for (const t of ["light", "dark"] as const) {
        await p.goto(`/issues/${dash}`)
        await theme(p, t)
        await expect(dep(p, old)).toBeVisible()
        await settled(p)
        await p.setViewportSize({ width: 390, height: 1500 })
        await settled(p)
        await p.screenshot({ path: `${shots}/deps-issue-${t}-390.png` })
        await p.setViewportSize({ width: 390, height: 844 })
        await p.goto(`/issues?project=${project()}`)
        await expect(row(p, release)).toBeVisible()
        await settled(p)
        await p.screenshot({ path: `${shots}/deps-list-${t}-390.png` })
        await p.goto(`/issues?project=${project()}&view=board`)
        await expect(card(p, release)).toBeVisible()
        await settled(p)
        await p.screenshot({ path: `${shots}/deps-board-${t}-390.png` })
      }
    }
    await phone.close()
  } finally {
    for (const k of created) pl(["issue", "update", k, "--status", "cancelled"])
  }
})
