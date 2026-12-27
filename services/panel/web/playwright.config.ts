import { defineConfig } from "@playwright/test"

const monitor = process.env.LAB_MODE || process.argv.some(arg => /(^|[/\\])monitor\.spec\.ts$/.test(arg))

export default defineConfig({
  testDir: "e2e",
  testIgnore: monitor ? [] : "**/monitor.spec.ts",
  timeout: 30_000,
  retries: 0,
  workers: 1,
  reporter: "list",
  use: {
    baseURL: process.env.PANEL_URL ?? "http://127.0.0.1:58080",
    channel: process.env.PANEL_BROWSER_CHANNEL ?? "chrome",
    viewport: { width: 1280, height: 900 },
  },
})
