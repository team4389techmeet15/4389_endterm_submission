import { defineConfig, chromium } from "@playwright/test";
import fs from "node:fs";
import { VIEWPORT } from "./tests/parity/constants";

const port = 5174;

// Same browser lookup as internal/walletbridge/playwright.config.ts, so one install serves both suites.
function resolveBrowser(): Record<string, unknown> {
  const customExe = process.env.PLAYWRIGHT_EXECUTABLE_PATH;
  if (customExe && fs.existsSync(customExe)) {
    return { launchOptions: { executablePath: customExe } };
  }
  const bundledExe = chromium.executablePath();
  if (bundledExe && fs.existsSync(bundledExe)) {
    return {};
  }
  return { channel: "chrome" };
}

export default defineConfig({
  testDir: "./tests",
  // Under node_modules so failure traces never show up as untracked files.
  outputDir: "./node_modules/.playwright-results",
  timeout: 20_000,
  fullyParallel: true,
  retries: 0,
  reporter: "list",
  use: {
    baseURL: `http://127.0.0.1:${port}`,
    trace: "retain-on-failure",
  },
  projects: [
    {
      name: "chromium",
      testIgnore: "parity/**",
      use: { browserName: "chromium", headless: true, ...resolveBrowser() },
    },
    {
      name: "parity",
      testDir: "./tests/parity",
      use: { browserName: "webkit", viewport: VIEWPORT },
    },
  ],
  // Dev mode, so src/bridge/api.ts loads src/dev/mockBackend.ts. These tests never see the real Go core.
  webServer: {
    command: `npx vite --host 127.0.0.1 --port ${port} --strictPort`,
    url: `http://127.0.0.1:${port}`,
    reuseExistingServer: false,
    timeout: 60_000,
  },
});
