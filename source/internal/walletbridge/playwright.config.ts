import { defineConfig, chromium } from "@playwright/test";
import fs from "node:fs";

function resolveUseConfig(): Record<string, unknown> {
  const customExe = process.env.PLAYWRIGHT_EXECUTABLE_PATH;
  if (customExe && fs.existsSync(customExe)) {
    return {
      browserName: "chromium",
      headless: true,
      launchOptions: { executablePath: customExe },
    };
  }
  const bundledExe = chromium.executablePath();
  if (bundledExe && fs.existsSync(bundledExe)) {
    return {
      browserName: "chromium",
      headless: true,
    };
  }
  return {
    browserName: "chromium",
    channel: "chrome",
    headless: true,
  };
}

export default defineConfig({
  testDir: "./web/tests",
  timeout: 20_000,
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: "list",
  use: resolveUseConfig(),
});
