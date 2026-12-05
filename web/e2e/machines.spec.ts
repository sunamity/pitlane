import { mkdirSync } from "node:fs"
import type { Page } from "@playwright/test"
import { expect, test } from "./fixtures"
import { env, login } from "./pitlane"

const GiB = 1024 ** 3

/** Three machines as the API would list them: a Linux box busy with other work, a Mac whose jobs run in a VM, and one that stopped reporting. */
function fakeMachines(now: number) {
  const ago = (s: number) => new Date(now - s * 1000).toISOString()
  return [
    {
      org: "default", name: "build-box", platform: "linux/amd64", version: "1.6.0", state: "active", online: true, waiting: false,
      budget: { cpus: 4, memory: "12GiB" }, labels: ["linux", "amd64"], jobs: ["j00000000000000a1", "j00000000000000a2"],
      free_cpus: 2, free_memory: 4 * GiB, last_seen: ago(2),
      host: { sampled_at: ago(4), cpu_percent: 71.4, cpus: 10, load1: 6.4, load5: 7.9, load15: 8.8, mem_total: 57 * GiB, mem_used: 41.3 * GiB, disk_total: 480 * GiB, disk_free: 212 * GiB },
    },
    {
      org: "default", name: "mbp-alice", platform: "darwin/arm64", version: "1.6.0", state: "active", online: true, waiting: true,
      budget: { cpus: 6, memory: "8GiB" }, labels: ["mac", "arm64"], jobs: [], free_cpus: 6, free_memory: 8 * GiB, last_seen: ago(1),
      host: { sampled_at: ago(9), cpu_percent: 18.2, cpus: 12, load1: 2.1, load5: 2.3, load15: 2.4, mem_total: 36 * GiB, mem_used: 22.4 * GiB, runtime_cpus: 6, runtime_mem_total: 8 * GiB },
    },
    {
      org: "default", name: "ci-arm", platform: "linux/arm64", version: "1.5.2", state: "active", online: false, waiting: false,
      budget: { cpus: 8, memory: "16GiB" }, labels: ["linux", "arm64"], jobs: [], free_cpus: 8, free_memory: 16 * GiB, last_seen: ago(260),
      host: { sampled_at: ago(262), stale: true, cpu_percent: 12, cpus: 8, load1: 0.4, load5: 0.5, load15: 0.6, mem_total: 32 * GiB, mem_used: 6.1 * GiB },
    },
  ]
}

function fakeJobs(now: number) {
  const job = (n: number, title: string, scope: string, mem: string, startedS: number) => ({
    id: `j00000000000000a${n}`, org: "default", seq: 40 + n, project: "shop", scope, commit: "5f1c0a2e9d".padEnd(40, "0"), project_version: 3,
    spec: { cost: { cpus: 1, memory: mem }, timeout_s: 1800 }, labels: { branch: "feat/checkout" }, title, priority: 0, state: "running", attempt: 1,
    machine: "build-box", submitted_by: "alice", created_at: new Date(now - startedS * 1000 - 5000).toISOString(), started_at: new Date(now - startedS * 1000).toISOString(),
    sched_cost: { cpus: 1, memory: 4 * GiB }, phase: "running",
  })
  return [job(1, "Checkout flow integration tests", "integration", "4GiB", 312), job(2, "Unit tests", "unit", "4GiB", 95)]
}

/** Serve the fake machines and jobs instead of the server's, for screenshots. */
async function fake(page: Page) {
  const now = Date.now()
  await page.route(/\/v1\/machines(\?.*)?$/, (r) => r.fulfill({ json: fakeMachines(now) }))
  await page.route(/\/v1\/machines\/requests(\?.*)?$/, (r) => r.fulfill({ json: [] }))
  await page.route(/\/v1\/jobs(\?.*)?$/, (r) => r.fulfill({ json: fakeJobs(now) }))
}

test("machines show the whole host above Pitlane's budget", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  await page.goto("/machines")
  // The test agent reports its host within seconds of starting; the page re-reads every 15 s.
  const card = page.locator(`[data-machine="${env("PITLANE_E2E_MACHINE")}"]`)
  await expect(card.locator('[data-host="fresh"]')).toBeVisible({ timeout: 40_000 })
  await expect(card.getByRole("meter", { name: /host CPU$/ })).toBeVisible()
  await expect(card.getByRole("meter", { name: /host memory$/ })).toBeVisible()
  await expect(card.locator("[data-budget]")).toContainText("Pitlane budget")
  await expect(page.locator("[data-summary-host]")).toContainText(/Hosts .*\d+ of \d+ GiB used/)
  await expect(page.locator("[data-summary-budget]")).toContainText("Pitlane reserved")
  await expect(page.locator("[data-machine]").getByText(/\bIdle\b/)).toHaveCount(0)

  // Fake machines: the hint for work outside Pitlane, a Mac's VM, a stale sample; no sideways scrolling on a phone.
  await fake(page)
  await page.reload()
  await expect(page.locator('[data-machine="build-box"] [data-busy-outside]')).toContainText("Busy outside Pitlane: 51% CPU, 33 GiB memory")
  await expect(page.locator('[data-machine="mbp-alice"] [data-host-vm]')).toContainText("Jobs run in a VM: 6 CPU · 8 GiB")
  await expect(page.locator('[data-machine="mbp-alice"] [data-busy-outside]')).toHaveCount(0)
  await expect(page.locator('[data-machine="ci-arm"] [data-host="stale"]')).toContainText("no recent stats")
  await expect(page.locator("[data-summary-host]")).toContainText("Hosts 42% CPU, 64 of 93 GiB used")
  await page.setViewportSize({ width: 390, height: 844 })
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)

  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) {
    mkdirSync(shots, { recursive: true })
    for (const theme of ["dark", "light"]) {
      for (const width of [1440, 390]) {
        await page.setViewportSize({ width, height: width === 390 ? 844 : 900 })
        await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), theme)
        await page.reload()
        await expect(page.locator('[data-machine="build-box"] [data-busy-outside]')).toBeVisible()
        await page.mouse.move(0, 0)
        await page.screenshot({ path: `${shots}/machines-${theme}-${width}.png` })
        if (width === 390) {
          await page.locator('[data-machine="ci-arm"]').scrollIntoViewIfNeeded()
          await page.screenshot({ path: `${shots}/machines-${theme}-${width}-end.png` })
        }
      }
    }
    await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
  }
  await page.unrouteAll()
  await page.setViewportSize({ width: 1440, height: 900 })
})
