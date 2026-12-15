import { mkdirSync } from "node:fs"
import type { Locator, Page } from "@playwright/test"
import { expect, test } from "./fixtures"
import { env, login, sessionPost } from "./pitlane"

const GiB = 1024 ** 3

/** Machines as the API would list them: a Linux box busy with other work, a Mac whose jobs run in a VM, one that stopped reporting, and an older agent held to its own budget. */
function fakeMachines(now: number) {
  const ago = (s: number) => new Date(now - s * 1000).toISOString()
  return [
    {
      org: "default", name: "build-box", platform: "linux/amd64", version: "1.6.0", state: "active", online: true, waiting: false,
      budget: { cpus: 4, memory: "12GiB" }, budget_override: { cpus: 4, memory: "12GiB" }, machine_budget: { cpus: 8, memory: "24GiB" }, server_budget: true,
      labels: ["linux", "amd64"], jobs: ["j00000000000000a1", "j00000000000000a2"],
      free_cpus: 2, free_memory: 4 * GiB, last_seen: ago(2),
      host: { sampled_at: ago(4), cpu_percent: 71.4, cpus: 10, load1: 6.4, load5: 7.9, load15: 8.8, mem_total: 57 * GiB, mem_used: 41.3 * GiB, disk_total: 480 * GiB, disk_free: 212 * GiB },
      min_free_disk: 15 * GiB,
    },
    {
      org: "default", name: "mbp-alice", platform: "darwin/arm64", version: "1.6.0", state: "active", online: true, waiting: true,
      budget: { cpus: 6, memory: "8GiB" }, labels: ["mac", "arm64"], jobs: [], free_cpus: 6, free_memory: 8 * GiB, last_seen: ago(1),
      host: {
        sampled_at: ago(9), cpu_percent: 18.2, cpus: 12, load1: 2.1, load5: 2.3, load15: 2.4, mem_total: 36 * GiB, mem_used: 22.4 * GiB, runtime_cpus: 6, runtime_mem_total: 8 * GiB,
        disk_total: 60 * GiB, disk_free: 4.3 * GiB, host_disk_total: 926 * GiB, host_disk_free: 29 * GiB,
      },
      min_free_disk: 15 * GiB, disk_state: "critical",
    },
    {
      org: "default", name: "ci-arm", platform: "linux/arm64", version: "1.5.2", state: "active", online: false, waiting: false,
      budget: { cpus: 2.75, memory: "7.75GiB" }, machine_budget: { cpus: 2.75, memory: "7.75GiB" },
      labels: ["linux", "arm64"], jobs: [], free_cpus: 2.75, free_memory: 7.75 * GiB, last_seen: ago(260),
      host: { sampled_at: ago(262), stale: true, cpu_percent: 12, cpus: 8, load1: 0.4, load5: 0.5, load15: 0.6, mem_total: 32 * GiB, mem_used: 6.1 * GiB },
    },
    {
      // An older agent with a server budget above its own: the scheduler holds it to its own.
      org: "default", name: "old-box", platform: "linux/amd64", version: "0.4.0", state: "active", online: false, waiting: false,
      budget: { cpus: 4, memory: "8GiB" }, budget_override: { cpus: 16, memory: "32GiB" }, machine_budget: { cpus: 4, memory: "8GiB" },
      labels: ["linux"], jobs: [], free_cpus: 4, free_memory: 8 * GiB, last_seen: ago(600),
    },
    {
      // Docker Desktop does not start: the agent says so and takes no jobs.
      org: "default", name: "pc-dave", platform: "linux/amd64", version: "1.6.0", state: "active", online: true, waiting: false,
      budget: { cpus: 4, memory: "8GiB" }, labels: ["linux"], jobs: [], free_cpus: 4, free_memory: 8 * GiB, last_seen: ago(3),
      unhealthy: "Docker not responding: docker: 503: Docker Desktop is unable to start",
    },
    {
      // Quarantined after infrastructure errors in a row; someone resumed it from a pause before.
      org: "default", name: "pc-erin", platform: "linux/amd64", version: "1.6.0", state: "active", online: true, waiting: false,
      budget: { cpus: 4, memory: "8GiB" }, labels: ["linux"], jobs: [], free_cpus: 4, free_memory: 8 * GiB, last_seen: ago(3),
      infra_errors: 3, state_by: "bob", state_at: ago(7200),
      quarantine: { reason: "helper image pitlane-base:v1.6.0: no space left on device", since: ago(180), until: new Date(now + 12 * 60_000).toISOString(), wait: "15m" },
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
  // Disks: the one jobs fill (a Mac's VM disk, nearly full) and the Mac's own; the Linux box has room.
  await expect(page.locator('[data-machine="mbp-alice"] [data-disk="critical"]')).toContainText("Disk full for jobs: 4.3 GiB free, needs 15 GiB; no new jobs")
  await expect(page.locator('[data-machine="mbp-alice"]').getByRole("meter", { name: /disk for jobs$/ })).toBeVisible()
  await expect(page.locator('[data-machine="mbp-alice"] [data-host="fresh"]')).toContainText("4.3 GiB free")
  await expect(page.locator('[data-machine="mbp-alice"] [data-host="fresh"]')).toContainText(/Mac\s*29 GiB free/)
  await expect(page.locator('[data-machine="build-box"] [data-host="fresh"]')).toContainText("212 GiB free")
  await expect(page.locator('[data-machine="build-box"] [data-disk]')).toHaveCount(0)
  await expect(page.locator('[data-machine="ci-arm"] [data-host="stale"]')).toContainText("no recent stats")
  // Health: a runtime that does not answer, a quarantine with its trial, who resumed it.
  await expect(page.locator('[data-machine="pc-dave"] [data-unhealthy]')).toContainText(
    "Unhealthy: Docker not responding: docker: 503: Docker Desktop is unable to start; takes no jobs until it answers",
  )
  await expect(page.locator('[data-machine="pc-erin"] [data-quarantine="waiting"]')).toContainText(
    "Quarantined after 3 infrastructure errors in a row: helper image pitlane-base:v1.6.0: no space left on device; a trial job in",
  )
  await expect(page.locator('[data-machine="pc-erin"] [data-state-by]')).toContainText("Resumed by bob")
  await expect(page.locator('[data-machine="build-box"] [data-unhealthy], [data-machine="build-box"] [data-quarantine]')).toHaveCount(0)
  await page.getByRole("button", { name: "Actions for pc-erin" }).click()
  await expect(page.getByRole("menuitem", { name: /Lift quarantine/ })).toBeVisible()
  await page.keyboard.press("Escape")
  await expect(page.locator("[data-summary-host]")).toContainText("Hosts 42% CPU, 64 of 93 GiB used")
  // A budget set on the server: marked on the card; the dialog shows the host's size and the machine's own, and warns past the host.
  await expect(page.locator('[data-machine="build-box"] [data-budget-set]')).toHaveText("Set here, its own: 8 CPU · 24GiB")
  await expect(page.locator('[data-machine="mbp-alice"] [data-budget-set]')).toHaveCount(0)
  await expect(page.locator('[data-machine="old-box"] [data-budget-capped]')).toHaveText("Set here: 16 CPU · 32GiB, held to its own until its agent is upgraded")
  await expect(page.locator('[data-machine="build-box"] [data-budget-capped]')).toHaveCount(0)
  await page.getByRole("button", { name: "Actions for build-box" }).click()
  await page.getByRole("menuitem", { name: /Edit budget/ }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByLabel("CPUs")).toHaveValue("4")
  await expect(dialog.getByLabel("Memory")).toHaveValue("12GiB")
  await expect(dialog.locator("[data-budget-hint]")).toContainText("Its host: 10 CPU · 57 GiB")
  await expect(dialog.locator("[data-budget-hint]")).toContainText("Machine's own: 8 CPU · 24GiB")
  await expect(dialog.getByRole("button", { name: "Use the machine's own" })).toBeVisible()
  await expect(dialog.locator("[data-budget-old]")).toHaveCount(0)
  await expect(dialog.locator("[data-budget-over]")).toHaveCount(0)
  await expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled() // nothing changed yet
  await dialog.getByLabel("CPUs").fill("12")
  await expect(dialog.getByRole("button", { name: "Save" })).toBeEnabled()
  await expect(dialog.locator("[data-budget-over]")).toContainText("More than the host has")
  if (process.env.PITLANE_E2E_SHOTS) {
    mkdirSync(process.env.PITLANE_E2E_SHOTS, { recursive: true })
    await dialog.screenshot({ path: `${process.env.PITLANE_E2E_SHOTS}/machines-budget-dialog.png` })
  }
  await page.keyboard.press("Escape")
  await expect(dialog).toHaveCount(0)
  // Exact values, never rounded; an agent that does not apply the server's budget gets the note.
  await page.getByRole("button", { name: "Actions for ci-arm" }).click()
  await page.getByRole("menuitem", { name: /Edit budget/ }).click()
  await expect(dialog.getByLabel("CPUs")).toHaveValue("2.75")
  await expect(dialog.getByLabel("Memory")).toHaveValue("7.75GiB")
  await expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled()
  await expect(dialog.locator("[data-budget-old]")).toContainText("until it is upgraded, a budget set here can only lower it")
  await page.keyboard.press("Escape")
  await expect(dialog).toHaveCount(0)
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

test("an admin sets a machine's budget here, then goes back to the machine's own", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  await page.goto("/machines")
  const name = env("PITLANE_E2E_MACHINE")
  const card = page.locator(`[data-machine="${name}"]`)
  const edit = async () => {
    await card.getByRole("button", { name: `Actions for ${name}` }).click()
    await page.getByRole("menuitem", { name: /Edit budget/ }).click()
    return page.getByRole("dialog")
  }
  // Never leave the shared test machine at 1 CPU for the specs after this one, even on a failure.
  try {
    await budgetRoundTrip(page, card, edit)
  } finally {
    await sessionPost(page, `/v1/machines/${name}/budget`, { reset: true })
  }
})

async function budgetRoundTrip(page: Page, card: Locator, edit: () => Promise<Locator>) {
  let dialog = await edit()
  await expect(dialog.locator("[data-budget-hint]")).toContainText("Machine's own:")
  // The test agent applies a budget set on the server (its lease polls say so): no note.
  await expect(dialog.locator("[data-budget-old]")).toHaveCount(0)
  await expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled()
  await expect(dialog.getByRole("button", { name: "Use the machine's own" })).toHaveCount(0)
  const jobs = dialog.getByLabel("Maximum concurrent jobs")
  await expect(jobs).toHaveValue("")
  await jobs.fill("1.5")
  await expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled()
  await jobs.fill("1")
  const request = page.waitForRequest((r) => r.url().endsWith("/budget") && r.method() === "POST")
  await dialog.getByRole("button", { name: "Save" }).click()
  expect((await request).postDataJSON()).toEqual({ jobs: 1 })
  await expect(dialog).toHaveCount(0)
  await expect(card.locator("[data-budget]")).toContainText("0 of 1 · 1 free")
  dialog = await edit()
  await expect(dialog.getByLabel("CPUs")).toHaveValue("2")
  await expect(dialog.getByLabel("Memory")).toHaveValue("2GiB")
  await expect(dialog.getByLabel("Maximum concurrent jobs")).toHaveValue("1")
  await dialog.getByLabel("CPUs").fill("1")
  await dialog.getByLabel("Memory").fill("1GiB")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(card.locator("[data-budget-set]")).toContainText("Set here, its own: 2 CPU · 2GiB")
  await expect(card.getByRole("meter", { name: /CPU reserved$/ })).toHaveAttribute("aria-valuemax", "1")

  dialog = await edit()
  await expect(dialog.getByLabel("CPUs")).toHaveValue("1")
  await expect(dialog.getByLabel("Maximum concurrent jobs")).toHaveValue("1")
  await dialog.getByLabel("Maximum concurrent jobs").fill("")
  const clear = page.waitForRequest((r) => r.url().endsWith("/budget") && r.method() === "POST")
  await dialog.getByRole("button", { name: "Save" }).click()
  expect((await clear).postDataJSON()).toEqual({ jobs: 0 })
  await expect(dialog).toHaveCount(0)
  await expect(card.getByRole("meter", { name: /job slots reserved$/ })).toHaveCount(0)
  dialog = await edit()
  await expect(dialog.getByLabel("CPUs")).toHaveValue("1")
  await expect(dialog.getByLabel("Memory")).toHaveValue("1GiB")
  await expect(dialog.getByLabel("Maximum concurrent jobs")).toHaveValue("")
  await dialog.getByRole("button", { name: "Use the machine's own" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(card.locator("[data-budget-set]")).toHaveCount(0)
  await expect(card.getByRole("meter", { name: /job slots reserved$/ })).toHaveCount(0)
}
