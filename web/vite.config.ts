import path from "node:path"
import tailwindcss from "@tailwindcss/vite"
import react from "@vitejs/plugin-react"
import { defineConfig } from "vite"

export default defineConfig({
  plugins: [react(), tailwindcss()],
  // `npm run dev` talks to a running `pitlane serve` (default the local one) for /v1.
  server: {
    proxy: { "/v1": { target: process.env.PITLANE_DEV_SERVER ?? "http://127.0.0.1:7420" } },
  },
  resolve: {
    alias: { "@": path.resolve(import.meta.dirname, "./src") },
  },
  build: {
    outDir: "dist",
    assetsDir: "assets",
    // The vendor chunk (React, Radix, TanStack, cmdk) is ~550 kB raw, ~175 kB gzipped.
    chunkSizeWarningLimit: 600,
    rolldownOptions: {
      output: {
        // Long-lived vendor chunks, so an app change does not re-download the libraries.
        codeSplitting: {
          groups: [
            { name: "charts", test: /node_modules[\\/](recharts|d3-[^\\/]+|victory-vendor|es-toolkit|decimal\.js-light|@reduxjs|redux|reselect|immer|use-sync-external-store)[\\/]/ },
            { name: "markdown", test: /node_modules[\\/](react-markdown|remark-[^\\/]+|micromark[^\\/]*|mdast-[^\\/]+|unified|hast-[^\\/]+|unist-[^\\/]+|vfile[^\\/]*|property-information|space-separated-tokens|comma-separated-tokens|html-url-attributes|trim-lines|devlop|bail|trough|is-plain-obj|decode-named-character-reference|character-entities[^\\/]*|ccount|escape-string-regexp|markdown-table|longest-streak|zwitch|estree-util-[^\\/]+|style-to-[^\\/]+|inline-style-parser)[\\/]/ },
            { name: "vendor", test: /node_modules[\\/]/ },
          ],
        },
      },
    },
  },
})
