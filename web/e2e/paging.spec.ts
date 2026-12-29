import { execFileSync } from "node:child_process"
import type { Page } from "@playwright/test"
import { expect, test } from "./fixtures"
import { env, jobId, login, pl } from "./pitlane"

// The lists read the real server a page at a time: the first page, then more on request, each
// item once and none skipped. (issues.spec.ts and work.spec.ts cover their own lists.)

const project = () => env("PITLANE_E2E_PROJECT")
const JOBS = 55 // over the Queue's page of 50; two events each, over the Events page of 100
const APPROVALS = 23 // over the Approvals page of 20

async function post<T>(path: string, data: object = {}): Promise<T> {
  const res = await fetch(`${env("PITLANE_E2E_URL")}${path}`, {
    method: "POST",
    headers: { Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}`, "Content-Type": "application/json" },
    body: JSON.stringify(data),
  })
  const body = await res.text()
  if (!res.ok) throw new Error(`${path}: ${res.status} ${body}`)
  return (body ? JSON.parse(body) : undefined) as T
}

/** The limit and before of each read of a list the page makes. */
function reads(page: Page, path: string): { limit: string | null; before: string | null }[] {
  const seen: { limit: string | null; before: string | null }[] = []
  page.on("request", (r) => {
    const u = new URL(r.url())
    if (u.pathname === path) seen.push({ limit: u.searchParams.get("limit"), before: u.searchParams.get("before") })
  })
  return seen
}

test("the queue, events and approvals load a page at a time", async ({ page }) => {
  const run = `p${Date.now().toString(36)}` // unique per run: a retry on the same server
  const machine = `/v1/machines/${encodeURIComponent(env("PITLANE_E2E_MACHINE"))}`
  await post(`${machine}/drain`) // nothing here is to run
  try {
    // The CLI uploads the checkout's commit; the jobs below name it.
    await post(`/v1/jobs/${jobId(pl(["run", "--project", project(), "--scope", "run", "--title", "Upload the commit", "--detach", "--", "true"]))}/cancel`)
    const commit = execFileSync("git", ["-C", env("PITLANE_E2E_REPO"), "rev-parse", "HEAD"], { encoding: "utf8" }).trim()
    for (let i = 0; i < JOBS; i++) {
      const { job } = await post<{ job: { id: string } }>("/v1/jobs", {
        project: project(), scope: "run", commit, command: "true", title: `Paged job ${i}`, labels: { paging: run }, dedupe_key: "",
      })
      await post(`/v1/jobs/${job.id}/cancel`)
    }
  } finally {
    await post(`${machine}/resume`)
  }
  const subjects = Array.from({ length: APPROVALS }, (_, i) => `branch:${run}/${i}`)
  for (const s of subjects) {
    const at = `/v1/projects/${project()}/approvals/${encodeURIComponent(s)}`
    await post(`${at}/request`, { title: `Paged approval ${s}`, summary: "One of many.", head_sha: "b".repeat(40) })
    await post(`${at}/withdraw`) // leaves none pending for the other specs
  }

  await login(page, env("PITLANE_E2E_ADMIN"))
  const more = page.locator("[data-load-more]")

  // ---- queue ----
  const jobs = page.locator("[data-job-id]")
  await page.goto(`/?label=${encodeURIComponent(`paging=${run}`)}`)
  await expect(jobs).toHaveCount(50)
  await expect(page.getByText("50+", { exact: true }).first()).toBeVisible()
  await more.click()
  await expect(jobs).toHaveCount(JOBS)
  await expect(more).toHaveCount(0)
  const ids = await jobs.evaluateAll((els) => els.map((e) => e.getAttribute("data-job-id")))
  expect(new Set(ids).size).toBe(JOBS)

  // ---- events ----
  const events = reads(page, "/v1/events/list")
  await page.goto("/events?type=jobs")
  const rows = page.locator("main ol > li").filter({ hasNot: more })
  await expect(rows).toHaveCount(100)
  await more.click()
  await expect.poll(() => rows.count()).toBeGreaterThanOrEqual(2 * JOBS)
  expect(events.filter((r) => r.limit === "100").some((r) => r.before)).toBe(true)

  // ---- approvals ----
  const approvals = reads(page, "/v1/approvals")
  await page.goto("/approvals?tab=all")
  const cards = page.locator("[data-approval]")
  await expect(cards).toHaveCount(20)
  await more.click()
  await expect.poll(() => cards.count()).toBeGreaterThanOrEqual(APPROVALS)
  for (const s of subjects) await expect(page.locator(`[data-approval="${s}"]`)).toBeAttached()
  expect(approvals.filter((r) => r.limit === "20").some((r) => r.before)).toBe(true)
})
