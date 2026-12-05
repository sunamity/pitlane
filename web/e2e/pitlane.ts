// Helpers shared by the specs: the run's environment (web/e2e/run.sh), the CLI, logging in.
import type { Page } from "@playwright/test"
import { execFileSync } from "node:child_process"
import { expect } from "./fixtures"

export const env = (k: string) => {
  const v = process.env[k]
  if (!v) throw new Error(`${k} is not set: run web/e2e/run.sh`)
  return v
}

/** Runs the pitlane CLI against the test server with the admin token (extra: more environment). */
export function pl(args: string[], extra: Record<string, string> = {}): string {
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

/** The job id the CLI printed. */
export function jobId(out: string): string {
  const id = /\bj[0-9a-v]{16}\b/.exec(out)?.[0]
  if (!id) throw new Error(`no job id in: ${out}`)
  return id
}

/** POSTs as the page's web session: with its cookie and the CSRF token of GET /v1/session. */
export async function sessionPost(page: Page, path: string, data: object) {
  const { csrf } = (await (await page.request.get("/v1/session")).json()) as { csrf: string }
  return page.request.post(path, { headers: { "X-Pitlane-CSRF": csrf }, data })
}

export async function login(page: Page, token: string) {
  await page.goto("/login")
  await page.getByPlaceholder("plt_…").fill(token)
  await page.getByRole("button", { name: "Log in" }).click()
  await expect(page).toHaveURL(/\/$/)
}
