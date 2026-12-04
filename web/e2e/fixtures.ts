// The e2e's test and expect, with page navigations that survive a network change: Docker creates
// a network for every job on the runner, and Chromium can fail a navigation that overlaps it with
// net::ERR_NETWORK_CHANGED. Such a navigation is retried once.
import { test as base, type Page } from "@playwright/test"

export { expect } from "@playwright/test"

const changed = (e: unknown) => String(e).includes("ERR_NETWORK_CHANGED")

/** Makes page.goto and page.reload retry once on ERR_NETWORK_CHANGED. Returns the page. */
export function hardened(page: Page): Page {
  const goto = page.goto.bind(page)
  const reload = page.reload.bind(page)
  page.goto = async (url, opts) => {
    try {
      return await goto(url, opts)
    } catch (e) {
      if (!changed(e)) throw e
      return await goto(url, opts)
    }
  }
  page.reload = async (opts) => {
    try {
      return await reload(opts)
    } catch (e) {
      if (!changed(e)) throw e
      return await reload(opts)
    }
  }
  return page
}

export const test = base.extend({
  page: async ({ page }, use) => {
    await use(hardened(page))
  },
})
