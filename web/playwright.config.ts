import { defineConfig, devices } from "@playwright/test"

// Run through e2e/run.sh, which starts a real server and agent and exports PITLANE_E2E_*.
export default defineConfig({
  testDir: "./e2e",
  timeout: 120_000,
  expect: { timeout: 20_000 },
  fullyParallel: false,
  workers: 1,
  // One retry on CI: Chromium on a runner can fail a navigation when Docker changes the host's
  // networks (net::ERR_NETWORK_CHANGED); e2e/fixtures.ts also retries such a navigation once.
  retries: process.env.CI ? 1 : 0,
  reporter: [["list"]],
  use: {
    baseURL: process.env.PITLANE_E2E_URL,
    trace: "retain-on-failure",
    viewport: { width: 1440, height: 900 },
  },
  projects: [
    {
      name: "chromium",
      use: { ...devices["Desktop Chrome"], viewport: { width: 1440, height: 900 }, launchOptions: { executablePath: process.env.PW_CHROMIUM || undefined } },
    },
  ],
})
