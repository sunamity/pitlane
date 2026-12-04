import { execFileSync } from "node:child_process"
import { expect, test, type Page } from "@playwright/test"

const env = (k: string) => {
  const v = process.env[k]
  if (!v) throw new Error(`${k} is not set: run web/e2e/run.sh`)
  return v
}

/** Runs the pitlane CLI against the test server with the admin token. */
function pl(args: string[]): string {
  return execFileSync(env("PITLANE_E2E_BIN"), args, {
    cwd: env("PITLANE_E2E_REPO"),
    env: { ...process.env, HOME: env("PITLANE_E2E_HOME"), XDG_CONFIG_HOME: `${env("PITLANE_E2E_HOME")}/.config`, PITLANE_SERVER: env("PITLANE_E2E_URL"), PITLANE_TOKEN: env("PITLANE_E2E_ADMIN") },
    encoding: "utf8",
  })
}

/** Submits a job with the CLI, as an agent would, and returns its id. */
function submit(title: string, description: string): string {
  const out = pl(["run", "--project", "web-e2e", "--scope", "stream", "--title", title, "--description", description, "--label", "requester=e2e", "--detach"])
  const id = /\bj[0-9a-v]{16}\b/.exec(out)?.[0]
  if (!id) throw new Error(`no job id in: ${out}`)
  return id
}

async function login(page: Page, token: string) {
  await page.goto("/login")
  await page.getByPlaceholder("plt_…").fill(token)
  await page.getByRole("button", { name: "Log in" }).click()
  await expect(page).toHaveURL(/\/$/)
}

test("log in, follow a job's live log, cancel it, add a machine", async ({ page }) => {
  // A deep link while logged out goes to the login page and comes back after logging in.
  await page.goto("/machines")
  await expect(page).toHaveURL(/\/login\?next=%2Fmachines/)
  await page.getByPlaceholder("plt_…").fill("plt_not-a-token")
  await page.getByRole("button", { name: "Log in" }).click()
  await expect(page.getByRole("alert")).toContainText("unknown or was revoked")
  await page.getByPlaceholder("plt_…").fill(env("PITLANE_E2E_ADMIN"))
  await page.getByRole("button", { name: "Log in" }).click()
  await expect(page).toHaveURL(/\/machines$/)
  await expect(page.getByText(env("PITLANE_E2E_MACHINE"), { exact: true })).toBeVisible()

  // A job submitted by "an agent" shows up live in the queue with its title.
  await page.goto("/")
  const title = `E2E: stream a log ${Date.now()}`
  const id = submit(title, "Streams a line every half second.\n\nSee [the docs](https://example.com/docs).")
  const row = page.locator(`[data-job-id="${id}"]`)
  await expect(row).toContainText(title)
  await row.click()
  await expect(page).toHaveURL(new RegExp(`/jobs/${id}$`))
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(title)
  await expect(page.getByRole("link", { name: "the docs" })).toHaveAttribute("rel", "noopener noreferrer nofollow")

  // The log streams in while the job runs.
  const log = page.getByLabel("Job log")
  await expect(log).toContainText("step 3 of 600", { timeout: 60_000 })
  const count = async () => Number((await page.getByText(/^[\d,]+ lines$/).textContent())?.replace(/[^\d]/g, ""))
  const before = await count()
  await expect.poll(count, { timeout: 15_000 }).toBeGreaterThan(before + 3)

  // Cancel it with the confirm dialog; the page follows the job to its end.
  await page.getByRole("button", { name: "Cancel", exact: true }).click()
  await page.getByRole("alertdialog").getByRole("button", { name: "Stop and cancel" }).click()
  await expect(page.getByText("Cancelled", { exact: true }).first()).toBeVisible({ timeout: 60_000 })

  // Add machine: the server's install command if it has one, else the join command.
  await page.goto("/machines")
  await page.getByRole("button", { name: "Add machine" }).click()
  await page.getByRole("button", { name: "Create join code" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText(/install\.sh|pitlane machine join/)
  await expect(dialog).toContainText(`--server ${env("PITLANE_E2E_URL")}`)
  await expect(dialog).toContainText(/--code plj_[a-z2-7]{32}/)
})

test("a description cannot run script; the keyboard drives the queue", async ({ page }) => {
  let dialogs = 0
  page.on("dialog", (d) => {
    dialogs++
    void d.dismiss()
  })
  await login(page, env("PITLANE_E2E_ADMIN"))
  const id = submit("E2E: hostile description", '<img src=x onerror="alert(1)"> <b>raw</b>\n\n[bad](javascript:alert(1)) and [good](https://example.com/ok)')
  await page.goto(`/jobs/${id}`)
  await expect(page.getByRole("link", { name: "good" })).toHaveAttribute("href", "https://example.com/ok")
  await expect(page.getByRole("link", { name: "bad" })).toHaveCount(0)
  await expect(page.getByText("bad", { exact: true })).toBeVisible()
  const desc = page.locator("[data-description]")
  await expect(desc).toContainText("raw")
  expect(await desc.locator("img").count()).toBe(0)
  expect(await desc.locator("b").count()).toBe(0)
  expect(await page.locator('a[href^="javascript"]').count()).toBe(0)
  expect(dialogs).toBe(0)

  // j selects the first row, Enter opens it, c on a running job asks to cancel, g m goes to machines.
  await page.goto("/")
  await expect(page.locator("[data-job-id]").first()).toBeVisible()
  await page.keyboard.press("j")
  const selected = await page.locator('[aria-selected="true"]').getAttribute("data-job-id")
  expect(selected).toMatch(/^j[0-9a-v]{16}$/)
  await page.keyboard.press("Enter")
  await expect(page).toHaveURL(new RegExp(`/jobs/${selected}$`))
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
  await page.keyboard.press("c")
  await expect(page.getByRole("alertdialog")).toBeVisible()
  await page.keyboard.press("Escape")
  await expect(page.getByRole("alertdialog")).toHaveCount(0)
  await page.keyboard.press("g")
  await page.keyboard.press("m")
  await expect(page).toHaveURL(/\/machines$/)
  pl(["cancel", id])
})

test("a submit token sees no admin actions, and the server refuses them", async ({ page }) => {
  const out = pl(["token", "create", `e2e-dev-${Date.now()}`, "--scope", "submit"])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  await login(page, token)
  const nav = page.getByRole("navigation").or(page.locator("[data-sidebar=sidebar]"))
  await expect(nav.getByRole("link", { name: "Queue" })).toBeVisible()
  await expect(nav.getByRole("link", { name: "Tokens" })).toHaveCount(0)
  await expect(nav.getByRole("link", { name: "Usage" })).toHaveCount(0)
  await page.goto("/machines")
  await expect(page.getByText(env("PITLANE_E2E_MACHINE"), { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "Add machine" })).toHaveCount(0)
  await page.goto("/tokens")
  await expect(page.getByText("Tokens need an admin token.")).toBeVisible()
  // The API refuses it too, with the cookie alone.
  const res = await page.request.get("/v1/tokens")
  expect(res.status()).toBe(403)
  expect((await res.json()).code).toBe("forbidden")
})
