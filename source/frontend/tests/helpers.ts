import { expect, type Page } from "@playwright/test";

// Opens the app on a named mock scenario (src/dev/mockBackend.ts).
// shots=1 hides the dev-mock pill, which otherwise covers the Settings row in the sidebar.
// sinkLock: true opens the page under the dev sink lock (src/dev/sinkLock.ts).
// params adds more query parameters the mock reads, such as theme.
export async function gotoApp(page: Page, state: string, options: { sinkLock?: boolean; params?: Record<string, string> } = {}): Promise<void> {
  const lock = options.sinkLock ? "&sinklock=1" : "";
  const extra = Object.entries(options.params ?? {}).map(([k, v]) => `&${k}=${encodeURIComponent(v)}`).join("");
  await page.goto(`/?state=${encodeURIComponent(state)}&shots=1${lock}${extra}`);
}

// An exact name match, because "Open Settings" buttons in a chat also contain the word.
export async function openSettings(page: Page): Promise<void> {
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toBeVisible();
}
