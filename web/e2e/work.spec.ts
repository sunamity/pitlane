import { execFileSync } from "node:child_process"
import { createHash } from "node:crypto"
import { mkdirSync, writeFileSync } from "node:fs"
import type { Page } from "@playwright/test"
import { expect, test } from "./fixtures"
import { env, jobId, login, pl } from "./pitlane"

// The Work view against a real server and agent, with the stand-in GitHub of run.sh
// (fake-github.mjs): pull requests whose head commits are real Pitlane jobs, release-please's
// release PR, tags, and merged pull requests in and out of the latest release.

const repo = () => env("PITLANE_E2E_REPO")
/** The run's project (run.sh names it per run); its vcs repo is the stand-in GitHub's. */
const project = () => env("PITLANE_E2E_PROJECT")

function git(...args: string[]): string {
  return execFileSync("git", ["-C", repo(), "-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", ...args], { encoding: "utf8" }).trim()
}

/** Commits a change on a fresh branch from main and returns the head commit. */
function branch(name: string): string {
  git("checkout", "-q", "-B", name, "main")
  writeFileSync(`${repo()}/change-${name.replace(/\W+/g, "-")}.txt`, `${name} ${Date.now()} ${Math.random()}\n`)
  git("add", "-A")
  git("commit", "-qm", `change on ${name}`)
  return git("rev-parse", "HEAD")
}

/** Runs a command on the checked-out commit (a clean tree: the job's commit is HEAD), detached. */
function run(title: string, cmd: string[], extra: Record<string, string> = {}): string {
  return jobId(pl(["run", "--project", project(), "--scope", "run", "--title", title, "--detach", "--", ...cmd], extra))
}

function waitFinal(id: string) {
  try {
    pl(["wait", id])
  } catch {
    /* a failed job exits non-zero */
  }
}

async function setGitHub(state: object) {
  const res = await fetch(`${env("PITLANE_E2E_GITHUB_URL")}/_fake/state`, { method: "POST", body: JSON.stringify(state) })
  if (res.status !== 204) throw new Error(`fake GitHub: ${res.status}`)
}

/** Reloads until the locator shows up: reading the Work view asks the server to sync (at most
 * every 15 s), and the page refreshes on work.updated. */
async function eventually(page: Page, check: () => Promise<boolean>, timeout = 90_000) {
  await expect
    .poll(
      async () => {
        if (await check()) return true
        await page.reload()
        return check()
      },
      { timeout, intervals: [2_000, 5_000] },
    )
    .toBe(true)
}

const ago = (h: number) => new Date(Date.now() - h * 3600_000).toISOString()
/** A commit name that is no real commit's, stable per n. */
const fake = (n: number) => createHash("sha1").update(`fake ${n}`).digest("hex")

test("the Work view joins pull requests with jobs by stage, shows the next release, and updates live", async ({ page }) => {
  test.setTimeout(360_000)
  const agentEnv = { PITLANE_AGENT: "coder", PITLANE_SESSION: "s-retry", PITLANE_SESSION_TITLE: "Retry flaky uploads with backoff", PITLANE_MODEL: "model-e2e" }
  try {
    git("remote", "add", "origin", "https://github.com/example-org/web-e2e.git")
  } catch {
    /* already there */
  }
  // Quick jobs first, so the sleepers below do not hold them up on the 2-CPU machine.
  const failed = branch("fix/empty-state")
  const failedJob = run("Empty state when no jobs match", ["sh", "-c", "echo 'lint: 2 problems'; exit 1"])
  const passed = branch("feat/csv-export")
  const passedJob = run("Export runs as CSV", ["true"])
  branch("agent/retry-backoff")
  const agentJob = run("Retry flaky uploads with backoff", ["true"], agentEnv)
  for (const id of [failedJob, passedJob, agentJob]) waitFinal(id)
  const running = branch("feature/login-form")
  const runningJob = run("Login form with passkeys", ["sleep", "600"])
  const warm = branch("perf/cache-warmup")
  const warmJob = run("Warm the dependency cache", ["sleep", "600"])
  branch("agent/flaky-test")
  const queuedJob = run("Quarantine the flaky upload test", ["sleep", "600"], { ...agentEnv, PITLANE_SESSION: "s-flaky", PITLANE_SESSION_TITLE: "Quarantine a flaky test" })
  git("checkout", "-q", "main")

  const m39 = fake(0x39), m38 = fake(0x38), m37 = fake(0x37)
  const github = {
    prs: [
      { number: 45, title: "perf: warm the dependency cache before tests", author: "dev-c", head_ref: "perf/cache-warmup", head_sha: warm, state: "open", reviewers: ["dev-a"], updated_at: ago(0.2) },
      { number: 44, title: "chore(main): release 1.5.0", author: "release-bot", head_ref: "release-please--branches--main", head_sha: fake(0x44), state: "open", labels: ["autorelease: pending"], updated_at: ago(0.5) },
      { number: 43, title: "docs: explain the Work view", author: "dev-b", head_ref: "docs/work-view", head_sha: fake(0x43), state: "open", draft: true, updated_at: ago(3) },
      { number: 42, title: "feat: log in with passkeys", author: "dev-a", head_ref: "feature/login-form", head_sha: running, state: "open", labels: ["auth"], updated_at: ago(0.1) },
      { number: 41, title: "fix: empty state when no jobs match", author: "dev-b", head_ref: "fix/empty-state", head_sha: failed, state: "open", updated_at: ago(1) },
      { number: 40, title: "feat: export runs as CSV", author: "dev-c", head_ref: "feat/csv-export", head_sha: passed, state: "open", labels: ["ui"], updated_at: ago(2) },
      { number: 39, title: "feat: group the queue by branch", author: "dev-a", head_ref: "feat/group", head_sha: fake(0x139), state: "closed", updated_at: ago(2), closed_at: ago(2), merged_at: ago(2), merge_sha: m39 },
      { number: 38, title: "fix: keep the log scrolled to the end", author: "dev-b", head_ref: "fix/scroll", head_sha: fake(0x138), state: "closed", updated_at: ago(30), closed_at: ago(30), merged_at: ago(30), merge_sha: m38 },
      { number: 37, title: "feat: profiles page", author: "dev-c", head_ref: "feat/profiles", head_sha: fake(0x137), state: "closed", updated_at: ago(50), closed_at: ago(50), merged_at: ago(50), merge_sha: m37 },
      // Older released work: enough that the Released stage shows a page and "Show more".
      ...Array.from({ length: 22 }, (_, i) => ({ number: 10 + i, title: `chore: older change ${10 + i}`, author: "dev-b", head_ref: `chore/old-${10 + i}`, head_sha: fake(0x200 + i),
        state: "closed", updated_at: ago(60 + i), closed_at: ago(60 + i), merged_at: ago(60 + i), merge_sha: fake(0x300 + i) })),
    ],
    reviews: { 42: [{ user: "dev-b", state: "APPROVED" }], 40: [{ user: "dev-a", state: "APPROVED" }], 41: [{ user: "dev-a", state: "CHANGES_REQUESTED" }] },
    check_runs: {
      [running]: [{ name: "build", status: "completed", conclusion: "success" }],
      [failed]: [
        { name: "build", status: "completed", conclusion: "success" },
        { name: "lint", status: "completed", conclusion: "failure" },
      ],
      [passed]: [
        { name: "build", status: "completed", conclusion: "success" },
        { name: "lint", status: "completed", conclusion: "success" },
      ],
      [warm]: [{ name: "build", status: "in_progress", conclusion: null }],
      [fake(0x44)]: [{ name: "build", status: "completed", conclusion: "success" }],
    },
    statuses: { [passed]: [{ context: "ci/preview", state: "success" }] },
    tags: ["v1.4.0", "v1.3.2"],
    compares: {
      "v1.4.0...main": {
        status: "ahead",
        commits: [
          { sha: m39, message: "feat: group the queue by branch (#39)", author: "dev-a" },
          { sha: fake(0xc1), message: "fix: tooltip flicker on hover", author: "dev-b" },
          { sha: fake(0xc2), message: "chore(deps): bump the build tooling", author: "dev-c" },
        ],
      },
      [`v1.4.0...${m39}`]: { status: "ahead" },
      [`v1.4.0...${m38}`]: { status: "behind" },
      [`v1.4.0...${m37}`]: { status: "identical" },
    },
  }
  await setGitHub(github)

  await login(page, env("PITLANE_E2E_ADMIN"))
  await page.getByRole("link", { name: "Work" }).click()
  await expect(page).toHaveURL(/\/work$/)
  const item = (key: string) => page.locator(`[data-work-item="${key}"]`)
  // Released work is folded until opened, then shown 20 at a time; the choice outlives a reload.
  const released = page.locator('[data-stage-toggle="released"]')
  await eventually(page, async () => /24/.test((await released.textContent({ timeout: 2_000 }).catch(() => "")) ?? ""))
  await expect(released).toHaveAttribute("aria-expanded", "false")
  await expect(page.locator('[data-stage-group="released"] [data-work-item]')).toHaveCount(0)
  await released.click()
  await expect(page.locator('[data-stage-group="released"] [data-work-item]')).toHaveCount(20)
  await expect(page.locator('[data-show-more="released"]')).toContainText("Show 4 more")
  await page.locator('[data-show-more="released"]').click()
  await expect(page.locator('[data-stage-group="released"] [data-work-item]')).toHaveCount(24)
  await expect(page.locator('[data-show-more="released"]')).toHaveCount(0)
  await page.reload()
  await expect(released).toHaveAttribute("aria-expanded", "true")

  // Each pull request is in its stage, joined with its head commit's jobs.
  const stages: Record<string, string> = {
    "pr:45": "testing", "pr:42": "testing", "pr:41": "failed", "pr:40": "ready", "pr:43": "building", "pr:44": "ready",
    "pr:39": "merged", "pr:38": "released", "pr:37": "released", "branch:agent/retry-backoff": "ready", "branch:agent/flaky-test": "testing",
  }
  for (const [key, stage] of Object.entries(stages)) await expect(item(key), key).toHaveAttribute("data-stage", stage, { timeout: 30_000 })
  await expect(item("pr:42").locator(`[data-work-job="${runningJob}"]`)).toBeVisible()
  await expect(item("pr:41")).toContainText("Changes")
  await expect(item("pr:41").locator("[data-checks]")).toHaveAttribute("data-checks", "failing")
  await expect(item("pr:40").locator("[data-review]")).toHaveAttribute("data-review", "approved")
  await expect(item("pr:38").locator("[data-released]")).toHaveText("v1.4.0")
  await expect(item("branch:agent/retry-backoff")).toContainText("coder")
  await expect(item("branch:agent/flaky-test").locator(`[data-work-job="${queuedJob}"]`)).toBeVisible()
  await expect(page.locator('[data-stage-tab="released"]')).toContainText("24")

  // The next release: release-please's PR names 1.5.0; #39 and two commits wait.
  const bar = page.locator("[data-release-bar]")
  await expect(bar.locator("[data-versions]")).toContainText("v1.4.0")
  await expect(bar.locator("[data-next]")).toHaveText("1.5.0")
  await expect(bar.locator('[data-release-pr="44"]')).toHaveAttribute("href", "https://github.com/example-org/web-e2e/pull/44")
  await expect(bar.locator('[data-released-marker="v1.4.0"]')).toContainText("24 PRs")
  for (const g of ["feat", "fix", "other"]) await expect(bar.locator(`[data-group="${g}"]`)).toContainText("1")
  await bar.getByRole("button", { name: "Changes waiting" }).click()
  await expect(bar).toContainText("feat: group the queue by branch")
  await expect(bar).toContainText("fix: tooltip flicker on hover")

  // Filters: text, then author or agent.
  await page.getByLabel("Filter work").fill("csv")
  await expect(item("pr:40")).toBeVisible()
  await expect(item("pr:41")).toHaveCount(0)
  await page.getByLabel("Filter work").fill("")
  await page.getByRole("button", { name: "Author" }).click()
  await page.getByRole("menuitemradio", { name: "coder" }).click()
  await expect(item("branch:agent/retry-backoff")).toBeVisible()
  await expect(item("pr:42")).toHaveCount(0)
  await page.getByRole("button", { name: "Clear Author" }).click()
  await expect(item("pr:42")).toBeVisible()

  // A phone: no sideways scrolling.
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(item("pr:42")).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
  await page.setViewportSize({ width: 1440, height: 900 })

  const shots = process.env.PITLANE_E2E_SHOTS
  if (shots) {
    mkdirSync(shots, { recursive: true })
    for (const theme of ["dark", "light"]) {
      for (const width of [1440, 390]) {
        await page.setViewportSize({ width, height: width === 390 ? 844 : 900 })
        await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), theme)
        await page.reload()
        await expect(item("pr:42")).toBeVisible()
        await page.getByRole("button", { name: "Changes waiting" }).click()
        await expect(bar).toContainText("feat: group the queue by branch")
        await page.mouse.move(0, 0)
        await page.screenshot({ path: `${shots}/work-${theme}-${width}.png`, fullPage: width === 390 })
      }
    }
    await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.reload()
  }

  // Live: a job ending moves its pull request without a reload.
  pl(["cancel", runningJob])
  await expect(item("pr:42")).toHaveAttribute("data-stage", "building", { timeout: 30_000 })
  await expect(item("pr:42")).toContainText("jobs cancelled")

  // A sync that changed something is announced as work.updated.
  const evs = await page.request.get("/v1/events/list?types=work.updated")
  expect((await evs.json()).length).toBeGreaterThan(0)

  // A token GitHub refuses: "GitHub not connected", and the jobs' branches stay.
  await setGitHub({ ...github, token: "revoked" })
  await eventually(page, async () => (await page.locator('[data-vcs-notice="disconnected"]').count()) > 0)
  await expect(page.locator('[data-vcs-notice="disconnected"]')).toContainText("GitHub not connected")
  await expect(page.locator('[data-vcs-notice="disconnected"]')).toContainText("401")
  await expect(item("branch:agent/retry-backoff")).toBeVisible()
  if (shots) {
    for (const theme of ["dark", "light"]) {
      await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), theme)
      await page.reload()
      await expect(page.locator('[data-vcs-notice="disconnected"]')).toBeVisible()
      await page.screenshot({ path: `${shots}/work-disconnected-${theme}-1440.png` })
    }
    await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
  }
  await setGitHub(github)

  // A read login sees no Work page: the only project keeps its pull requests to operate and
  // above (vcs.expose), and the page says how to change that. (A project without vcs would show
  // it its jobs' branches.)
  await page.context().clearCookies()
  const read = pl(["token", "create", `e2e-work-read-${Date.now()}`, "--scope", "read"])
  await login(page, /plt_[a-z2-7]+/.exec(read)![0])
  await expect(page.getByRole("link", { name: "Queue" })).toBeVisible()
  await expect(page.getByRole("link", { name: "Work" })).toHaveCount(0)
  await page.goto(`/work?project=${project()}`)
  await expect(page.locator("[data-work-hidden]")).toContainText("vcs.expose: read")

  // A project without vcs: how to connect it.
  const plain = `${project()}-plain`
  const yaml = pl(["project", "get", project()]).replace(/^project: .*$/m, `project: ${plain}`).replace(/^vcs:[\s\S]*$/m, "")
  const file = `${env("PITLANE_E2E_HOME")}/plain.yaml`
  writeFileSync(file, yaml)
  pl(["project", "apply", file])
  await page.goto(`/work?project=${plain}`)
  await expect(page.getByText(`${plain} is not connected to a repository`)).toBeVisible()
  await expect(page.locator('[data-vcs-notice="unconfigured"]')).toBeVisible()
  await expect(page.getByText("provider: github")).toBeVisible()
  if (shots) {
    for (const theme of ["dark", "light"]) {
      await page.evaluate((t) => localStorage.setItem("pitlane-theme", t), theme)
      await page.reload()
      await expect(page.getByText("provider: github")).toBeVisible()
      await page.screenshot({ path: `${shots}/work-empty-${theme}-1440.png` })
    }
    await page.evaluate(() => localStorage.removeItem("pitlane-theme"))
  }

  for (const id of [warmJob, queuedJob]) pl(["cancel", id])
})
