import { execFileSync, spawn } from "node:child_process"
import { createHash } from "node:crypto"
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import type { Page } from "@playwright/test"
import { AccessTeam } from "./access"
import { expect, hardened, test } from "./fixtures"

const env = (k: string) => {
  const v = process.env[k]
  if (!v) throw new Error(`${k} is not set: run web/e2e/run.sh`)
  return v
}

/** Runs the pitlane CLI against the test server with the admin token (extra: more environment). */
function pl(args: string[], extra: Record<string, string> = {}): string {
  const agentEnv = { PITLANE_AGENT: "", PITLANE_SESSION: "", PITLANE_SESSION_TITLE: "", PITLANE_MODEL: "", PITLANE_LINK: "" }
  return execFileSync(env("PITLANE_E2E_BIN"), args, {
    cwd: env("PITLANE_E2E_REPO"),
    env: {
      ...process.env,
      ...agentEnv,
      HOME: env("PITLANE_E2E_HOME"),
      XDG_CONFIG_HOME: `${env("PITLANE_E2E_HOME")}/.config`,
      PITLANE_SERVER: env("PITLANE_E2E_URL"),
      PITLANE_TOKEN: env("PITLANE_E2E_ADMIN"),
      ...extra,
    },
    encoding: "utf8",
  })
}

/** Submits a job with the CLI, as an agent would, and returns its id. Each submission snapshots a
 * work tree changed just before, so it is a new job rather than joining an identical active one. */
function submit(title: string, description: string, extraEnv: Record<string, string> = {}, scope = "stream"): string {
  writeFileSync(`${env("PITLANE_E2E_REPO")}/submission.txt`, `${title} ${Date.now()} ${Math.random()}\n`)
  const out = pl(["run", "--project", env("PITLANE_E2E_PROJECT"), "--scope", scope, "--title", title, "--description", description, "--label", "requester=e2e", "--detach"], extraEnv)
  const id = /\bj[0-9a-v]{16}\b/.exec(out)?.[0]
  if (!id) throw new Error(`no job id in: ${out}`)
  return id
}

function newToken(scope: string): string {
  const out = pl(["token", "create", `e2e-${scope}-${Date.now()}`, "--scope", scope])
  const token = /plt_[a-z2-7]+/.exec(out)?.[0]
  if (!token) throw new Error(`no token in: ${out}`)
  return token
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
  await expect(dialog).toContainText(`${env("PITLANE_E2E_URL")}/install.sh`)
  await expect(dialog).toContainText(/PITLANE_JOIN_CODE='?plj_[a-z2-7]{32}/)
  await expect(dialog).toContainText(/--server '?http:\/\/127\.0\.0\.1/)
  await expect(dialog.locator("[data-invite-steps] li")).not.toHaveCount(0)
  await expect(dialog).not.toContainText("--code plj_")
})

test("the queue says why a job waits and when it is predicted to start", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  // The machine has 2 CPUs; each job takes 1: two run, the third waits for one of them to end.
  const stamp = Date.now()
  const ids = [1, 2, 3].map((n) => submit(`E2E: fill the machine ${n} ${stamp}`, "Keeps a CPU busy."))
  const waiting = page.locator(`[data-job-id="${ids[2]}"]`)
  await expect(waiting).toContainText(new RegExp(`Starts (~\\d+[mh]|soon) on ${env("PITLANE_E2E_MACHINE")}`), { timeout: 60_000 })
  await page.goto(`/jobs/${ids[2]}`)
  await expect(page.locator("[data-wait-reason]")).toContainText(`on ${env("PITLANE_E2E_MACHINE")}`)
  await expect(page.locator("[data-cost-table]")).toContainText("Declared")
  await expect(page.locator("[data-cost-table]")).toContainText("Scheduled")
  for (const i of ids) pl(["cancel", i])
})

test("a job waits for its service's readiness check; the spec shows ready and caches", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  const id = submit("E2E: waits for a service", "Its db is ready after 8 seconds.", {}, "services")
  await page.goto(`/jobs/${id}`)
  const setup = page.locator("[data-setup]")
  await expect(setup).toContainText("Waiting for service db to be ready", { timeout: 60_000 })
  // Gone once the service is ready and the command runs.
  await expect(setup).toHaveCount(0, { timeout: 60_000 })
  await page.getByText("Frozen spec").click()
  const spec = page.locator("pre").filter({ hasText: "ready:" })
  for (const want of [/command:\s+- test/, /interval: "?200ms/, /timeout: "?60s/, /db-data:\s*path: \/data\s*per_job: true/, "scope-cache: /root/.cache/e2e"]) await expect(spec).toContainText(want)
  pl(["cancel", id])
  // The project page names the readiness check next to the service.
  await page.goto(`/projects/${env("PITLANE_E2E_PROJECT")}`)
  const row = page.getByRole("row").filter({ has: page.getByRole("cell", { name: "services", exact: true }) })
  await expect(row).toContainText("db")
  await expect(row).toContainText("command test")
  const yaml = page.locator("pre").filter({ hasText: "scope-cache" })
  for (const want of ["ready:", "scope-cache: /root/.cache/e2e", /db-data:\s*path: \/data\s*per_job: true/]) await expect(yaml).toContainText(want)
})

test("the Agents page shows a session submitted with PITLANE_SESSION and PITLANE_AGENT", async ({ page }) => {
  const session = `e2e-session-${Date.now()}`
  const id = submit("E2E: an agent's job", "From a coding agent.", {
    PITLANE_SESSION: session,
    PITLANE_AGENT: "e2e-agent",
    PITLANE_SESSION_TITLE: "Teach the queue to group by branch",
    PITLANE_MODEL: "model-e2e",
    PITLANE_LINK: "https://agents.example.com/sessions/e2e",
  })
  await login(page, env("PITLANE_E2E_ADMIN"))
  await page.goto("/agents")
  const card = page.locator(`[data-agent-session="session:${session}/token:admin"]`)
  await expect(card).toContainText("Teach the queue to group by branch")
  await expect(card).toContainText("e2e-agent")
  await expect(card).toContainText("model-e2e")
  await expect(card.getByRole("link", { name: "Open the session" })).toHaveAttribute("href", "https://agents.example.com/sessions/e2e")
  await card.getByRole("button", { name: "Jobs" }).click()
  await expect(page).toHaveURL(new RegExp(`label=session%3D${session}`))
  await expect(page.locator(`[data-job-id="${id}"]`)).toBeVisible()
  // Grouped by session in the queue: one group, its latest state in the header.
  await page.goto(`/?group=session`)
  await expect(page.getByRole("row").filter({ hasText: session }).first()).toBeVisible()
  pl(["cancel", id])
})

test("the project page shows its built image per platform; the job says where it came from", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  writeFileSync(`${env("PITLANE_E2E_REPO")}/submission.txt`, `built ${Date.now()}\n`)
  const project = env("PITLANE_E2E_PROJECT")
  const out = pl(["run", "--project", project, "--scope", "built", "--title", "E2E: a built image", "--detach"])
  const id = /\bj[0-9a-v]{16}\b/.exec(out)?.[0]
  if (!id) throw new Error(`no job id in: ${out}`)
  pl(["wait", id]) // throws unless the job passed

  await page.goto(`/projects/${project}`)
  const panel = page.getByTestId("project-images")
  // Built on this machine's platform; nobody has built the other one.
  await expect(panel.locator('[data-image-state="built"]')).toHaveCount(1)
  await expect(panel.locator('[data-image-state="missing"]')).toHaveCount(1)
  await expect(panel).toContainText(`on ${env("PITLANE_E2E_MACHINE")}`)
  await expect(page.getByRole("cell", { name: /build context ci/ })).toBeVisible()

  await page.goto(`/jobs/${id}`)
  await expect(page.getByTestId("job-image")).toContainText(`built on ${env("PITLANE_E2E_MACHINE")}`)

  await page.goto("/images")
  await expect(page.locator(`[data-image^="${project}/"] [data-image-state="built"]`)).toHaveCount(1)
  await expect(page.getByRole("button", { name: new RegExp(`^Delete pitlane\\.local/${project}:`) })).toBeVisible()
})

test("a read token sees everything and is offered no action", async ({ page }) => {
  const id = submit("E2E: watched, not touched", "A read token can look at this.")
  await login(page, newToken("read"))
  await page.goto(`/jobs/${id}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText("E2E: watched, not touched")
  await expect(page.getByRole("button", { name: "Cancel", exact: true })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Prioritize" })).toHaveCount(0)
  await page.goto("/")
  await page.locator(`[data-job-id="${id}"]`).hover()
  await page.locator(`[data-job-id="${id}"]`).getByRole("button", { name: "Job actions" }).click()
  await expect(page.getByRole("menuitem", { name: /Cancel/ })).toHaveCount(0)
  await expect(page.getByRole("menuitem", { name: /Move to front/ })).toHaveCount(0)
  await page.keyboard.press("Escape")
  await page.goto("/machines")
  await expect(page.getByText(env("PITLANE_E2E_MACHINE"), { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "Add machine" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: /^Actions for / })).toHaveCount(0)
  await page.goto("/settings")
  await expect(page.locator(`[data-setting="preempt_after"]`)).toBeVisible()
  await expect(page.locator(`[data-setting="memory_limit_factor"]`)).toContainText(/1\.5$/)
  await expect(page.getByRole("button", { name: "Edit" })).toHaveCount(0)
  for (const p of ["/agents", "/profiles", "/events"]) {
    await page.goto(p)
    await expect(page.getByRole("heading", { level: 1 }).or(page.getByText("Events")).first()).toBeVisible()
  }
  // The server refuses writes from it, with the cookie and the CSRF token.
  const csrf = (await (await page.request.get("/v1/session")).json()).csrf as string
  const res = await page.request.post(`/v1/jobs/${id}/cancel`, { headers: { "X-Pitlane-CSRF": csrf }, data: {} })
  expect(res.status()).toBe(403)
  pl(["cancel", id])
})

// One Access team for the whole run, its key kept in a file: the server caches the key by key
// id, so a second key under the same id (another team, or a retry in a new worker) would not verify.
let team: AccessTeam | undefined
async function accessTeam(): Promise<AccessTeam> {
  if (!team) {
    team = new AccessTeam(env("PITLANE_E2E_ACCESS_AUD"), env("PITLANE_E2E_ACCESS_KEY"))
    await team.listen(Number(env("PITLANE_E2E_JWKS_PORT")))
  }
  return team
}
test.afterAll(async () => {
  await team?.close()
  team = undefined
})

test("Cloudflare Access logs people in on ui_listen; the API needs a login there", async ({ browser }) => {
  const team = await accessTeam()
  {
    const ui = env("PITLANE_E2E_UI_URL")
    // Without an assertion: the UI's login page, and 401 from the API; no installer on this port.
    const anon = await browser.newContext({ baseURL: ui })
    const p0 = hardened(await anon.newPage())
    await p0.goto("/")
    await expect(p0).toHaveURL(/\/login/)
    expect((await p0.request.get("/v1/jobs")).status()).toBe(401)
    expect((await p0.request.get("/install.sh")).status()).toBe(404)
    await anon.close()

    // The main listener ignores the assertion: Access logs people in on ui_listen only.
    const main = await browser.newContext({ extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("operator@example.com") } })
    expect((await main.request.get(`${env("PITLANE_E2E_URL")}/v1/me`)).status()).toBe(401)
    await main.close()

    // With one (as the proxy adds it to every request): logged in as the person, read only.
    const ctx = await browser.newContext({ baseURL: ui, extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": team.assertion("viewer@example.com") } })
    const page = hardened(await ctx.newPage())
    await page.goto("/")
    await expect(page).not.toHaveURL(/\/login/)
    await expect(page.getByRole("link", { name: "Queue" })).toBeVisible()
    await page.getByRole("button", { name: /viewer@example\.com/ }).click()
    await expect(page.locator("[data-via]")).toContainText("signed in via Cloudflare Access")
    await expect(page.locator("[data-via]")).toContainText("read")
    await page.keyboard.press("Escape")
    const me = await (await page.request.get("/v1/me")).json()
    expect(me).toMatchObject({ name: "viewer@example.com", auth: "proxy", via: "Cloudflare Access", scopes: ["read"] })
    await page.goto("/machines")
    await expect(page.getByRole("button", { name: "Add machine" })).toHaveCount(0)

    // Read sees env keys, never their values: in the API and on the project page.
    const project = await (await page.request.get(`/v1/projects/${env("PITLANE_E2E_PROJECT")}`)).json()
    expect(project.spec.env).toEqual({ E2E_SECRET: "••••" })
    await page.goto(`/projects/${env("PITLANE_E2E_PROJECT")}`)
    await expect(page.getByText("E2E_SECRET").first()).toBeVisible()
    await expect(page.locator("body")).not.toContainText("e2e-secret-value")
    // An admin token sees the value.
    const adminView = await (await page.request.get(`/v1/projects/${env("PITLANE_E2E_PROJECT")}`, { headers: { Authorization: `Bearer ${env("PITLANE_E2E_ADMIN")}` } })).json()
    expect(adminView.spec.env).toEqual({ E2E_SECRET: "e2e-secret-value" })
    await ctx.close()

    // A forged assertion is refused.
    const forged = new AccessTeam(env("PITLANE_E2E_ACCESS_AUD"))
    const bad = await browser.newContext({ baseURL: ui, extraHTTPHeaders: { "Cf-Access-Jwt-Assertion": forged.assertion("operator@example.com") } })
    expect((await bad.request.get("/v1/me")).status()).toBe(401)
    await bad.close()
  }
})

test("ui_listen: a Secure __Host- session cookie, Access beats a token session, invites need public_url", async ({ browser }) => {
  const team = await accessTeam()
  {
    const ui = env("PITLANE_E2E_UI_URL")
    // The tunnel terminates TLS in front of ui_listen: the cookie is always Secure, host-bound.
    const api = await browser.newContext({ baseURL: ui })
    const res = await api.request.post("/v1/session", { data: { token: env("PITLANE_E2E_ADMIN") } })
    expect(res.status()).toBe(200)
    const set = res.headersArray().filter((h) => h.name.toLowerCase() === "set-cookie").map((h) => h.value)
    expect(set).toHaveLength(1)
    expect(set[0]).toMatch(/^__Host-pitlane_session=pls_/)
    expect(set[0]).toContain("Secure")
    expect(set[0]).toContain("HttpOnly")
    expect(set[0]).toContain("Path=/")
    expect(set[0]).not.toContain("Domain")
    await api.close()

    const ctx = await browser.newContext({ baseURL: ui })
    const page = hardened(await ctx.newPage())

    // A token login in the browser on ui_listen works with that cookie.
    await page.goto("/login")
    await page.getByPlaceholder("plt_…").fill(env("PITLANE_E2E_ADMIN"))
    await page.getByRole("button", { name: "Log in" }).click()
    await expect(page).toHaveURL(new RegExp(`^${ui}/$`))
    expect((await ctx.cookies()).map((c) => c.name)).toContain("__Host-pitlane_session")

    // An admin adding a machine through the tunnel without public_url: refused, with what to set.
    await page.goto("/machines")
    await page.getByRole("button", { name: "Add machine" }).click()
    await page.getByRole("button", { name: "Create join code" }).click()
    await expect(page.getByRole("dialog").locator("[data-invite-error]")).toContainText("set public_url in serve.yaml so machines know the server's tailnet address")
    await page.keyboard.press("Escape")

    // A shared browser: the token session is still there, but Access signs someone else in.
    await ctx.setExtraHTTPHeaders({ "Cf-Access-Jwt-Assertion": team.assertion("viewer@example.com") })
    await page.goto("/")
    await page.getByRole("button", { name: /viewer@example\.com/ }).click()
    await expect(page.locator("[data-via]")).toContainText("signed in via Cloudflare Access")
    await ctx.close()
  }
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

test("a machine without a join code asks to join; the admin approves it under Pending", async ({ page }) => {
  await login(page, env("PITLANE_E2E_ADMIN"))
  await page.goto("/machines")
  await page.getByRole("button", { name: "Add machine" }).click()
  await expect(page.getByRole("dialog").locator("[data-invite-no-code]")).toContainText("run the installer with only --server and approve it here")
  await page.keyboard.press("Escape")
  await expect(page.getByRole("heading", { name: /^Pending/ })).toHaveCount(0)

  // A second machine (its own HOME, no agent) joins without a code, as the installer does.
  const name = `req-${Date.now()}`
  const home = mkdtempSync(join(tmpdir(), "pitlane-req-"))
  const child = spawn(
    env("PITLANE_E2E_BIN"),
    ["machine", "join", "--server", env("PITLANE_E2E_URL"), "--name", name, "--cpus", "1", "--memory", "1GiB", "--label", "asked", "--no-service", "--helper-image", env("PITLANE_E2E_IMAGE"), "--wait", "3m"],
    { env: { ...process.env, HOME: home, XDG_CONFIG_HOME: `${home}/.config`, PITLANE_SERVER: "", PITLANE_TOKEN: "", PITLANE_JOIN_CODE: "" } },
  )
  let out = ""
  child.stdout.on("data", (d) => (out += String(d)))
  child.stderr.on("data", (d) => (out += String(d)))
  const exited = new Promise<number>((resolve) => child.on("exit", (code) => resolve(code ?? -1)))
  try {
    const code = () => /verification code ([A-Z]+-\d{4})/.exec(out)?.[1] ?? ""
    await expect.poll(code, { timeout: 30_000 }).not.toBe("")
    const [word, digits] = code().split("-")
    const masked = (c: string) => `${c.split("-")[0]}-····` // what admins see: the digits only on the machine

    // It shows up live, with the code the machine printed, and the admin approves with a label.
    const row = page.locator(`[data-join-request="${masked(code())}"]`)
    await expect(row).toContainText(name)
    await expect(row).toContainText("127.0.0.1")
    await expect(row.getByLabel(`Verification code ${masked(code())}`)).toBeVisible()
    await expect(page.locator("body")).not.toContainText(code())
    await expect(row.locator("[data-source]")).toContainText("127.0.0.1")

    // A second request for the name of a machine that exists is flagged.
    const clash = await page.request.post("/v1/machines/requests", {
      data: {
        name: env("PITLANE_E2E_MACHINE"),
        budget: { cpus: 1, memory: "1GiB" },
        platform: "linux/amd64",
        version: "dev",
        token_hash: createHash("sha256").update(`plm_${Math.random()}`).digest("hex"),
      },
    })
    expect(clash.status(), await clash.text()).toBe(200)
    const clashCode = (await clash.json()).verify as string
    const clashRow = page.locator(`[data-join-request="${masked(clashCode)}"]`)
    await expect(clashRow.locator("[data-name-clash]")).toHaveText("name already in use")

    // Approving needs the digits the machine shows: wrong ones are refused by the server.
    await row.getByRole("button", { name: "Approve…" }).click()
    const dialog = page.getByRole("dialog")
    await expect(dialog).toContainText(`Approve ${name}`)
    const approve = dialog.getByRole("button", { name: "Approve", exact: true })
    await expect(approve).toBeDisabled()
    await dialog.getByLabel(`Digits after ${word}-`).fill(digits === "0000" ? "0001" : "0000")
    await approve.click()
    await expect(dialog.getByRole("alert")).toContainText("Check the code on the machine")
    await dialog.getByLabel(`Digits after ${word}-`).fill(digits)
    await dialog.getByLabel("Labels").fill("approved")
    await approve.click()

    // The machine picks up its token, writes its config, and appears in the list.
    expect(await Promise.race([exited, new Promise<number>((r) => setTimeout(() => r(-2), 90_000))]), out).toBe(0)
    await expect(row).toHaveCount(0)
    await expect(page.getByText(name, { exact: true })).toBeVisible()
    expect(readFileSync(`${home}/.config/pitlane/agent.yaml`, "utf8")).toContain("- approved")

    // Reject all from the address: the undecided request goes; the joined machine stays.
    await clashRow.getByRole("button", { name: `More for ${masked(clashCode)}` }).click()
    await page.getByRole("menuitem", { name: /Reject all from 127\.0\.0\.1/ }).click()
    await expect(clashRow).toHaveCount(0)
    await expect(page.getByRole("heading", { name: /^Pending/ })).toHaveCount(0)
    await expect(page.getByText(name, { exact: true })).toBeVisible()
  } finally {
    child.kill()
    try {
      pl(["machine", "remove", name])
    } catch {
      // not joined
    }
    rmSync(home, { recursive: true, force: true })
  }
})

test("a submit token sees no admin actions, and the server refuses them", async ({ page }) => {
  await login(page, newToken("submit"))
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
