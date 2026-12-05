import { expect, test, type Browser, type Page } from "@playwright/test";
import {
  advance,
  expectSameShot,
  expectSameStyles,
  freeze,
  openPort,
  openReference,
  referenceDir,
  VIEWPORT,
  type Theme,
} from "./harness";

// The shell chrome: the sidebar in three parts and the top bar. View bodies differ until their own tasks port them.
const SHELL = [".brand", "#snav", ".sfoot", ".top"];
const STYLED = ["#side", "#snav .ni", "#nind", "#gasChip", "#blkChip", "#modelBtn"];
const NAV = ["overview", "approvals", "contacts", "wallet", "settings", "agent"];
// Clock steps after a trigger; the CSS time is pinned to the running total, so the compared points are 0, 120 and 400 ms.
const STEPS = [0, 120, 280];
type Motion = "reduce" | "no-preference";

// Opens the reference agent home and the port on a scenario, both frozen on the same chat.
// The reference opens with no chat selected and the port opens the latest chat, so both select the first chat.
// The reference has no name (avatar "V", as in the port) and no WebGL, so its logo is the flat mark the port draws.
async function openBoth(browser: Browser, port: Page, theme: Theme, state: string, reducedMotion: Motion): Promise<Page> {
  const ref = await (await browser.newContext({ viewport: VIEWPORT, reducedMotion })).newPage();
  await openReference(ref, { view: "agent", theme, name: "", webgl: false });
  await openPort(port, { state, theme });
  await expect(port.locator("#snav .chat-i.on")).toHaveCount(1);
  await freeze(ref);
  await freeze(port);
  for (const page of [ref, port]) await page.locator("#snav .chat-i").first().click();
  for (const page of [ref, port]) await advance(page, 1000);
  return ref;
}

// Runs one step on both pages, then compares the shell at each clock point.
async function compareMotion(ref: Page, port: Page, name: string, act: (page: Page) => Promise<void>): Promise<void> {
  for (const page of [ref, port]) await act(page);
  let at = 0;
  for (const step of STEPS) {
    at += step;
    for (const page of [ref, port]) await advance(page, step, at);
    await expectSameShot(ref, port, `${name} at ${at} ms`, { animations: "allow", regions: SHELL });
  }
}

// Reads the mock's request log.
function mockCalls(page: Page): Promise<string[]> {
  return page.evaluate(() => [...((window as unknown as { __mockCalls?: string[] }).__mockCalls ?? [])]);
}

test.describe("shell parity", () => {
  test.skip(!referenceDir(), "VERITY_REFERENCE_DIR is not set");

  for (const theme of ["dark", "light"] as const) {
    test(`shell chrome, navigation, palette and tray in ${theme}`, async ({ browser, page }) => {
      test.setTimeout(120_000);
      const ref = await openBoth(browser, page, theme, "verity-empty", "no-preference");
      await expectSameShot(ref, page, `shell-${theme}`, { regions: SHELL });
      await expectSameStyles(ref, page, STYLED);

      for (const view of NAV) {
        await compareMotion(ref, page, `${theme} nav ${view}`, (p) => p.locator(`.ni[data-view="${view}"]`).click());
      }

      for (const p of [ref, page]) await p.locator("#cmdBtn").click();
      for (const p of [ref, page]) await advance(p, 400);
      await expectSameShot(ref, page, `${theme} command palette`, { regions: [".ck-in"] });
      for (const p of [ref, page]) await p.keyboard.press("Escape");
      for (const p of [ref, page]) await advance(p, 400);

      for (const p of [ref, page]) await p.locator("#bellBtn").click();
      for (const p of [ref, page]) await advance(p, 400);
      // The reference lists demo transfers; clearing them leaves the empty state the port shows.
      for (const p of [ref, page]) await p.locator('[data-nfa="clear"]').click();
      for (const p of [ref, page]) await advance(p, 400);
      await expectSameShot(ref, page, `${theme} notifications`, { regions: ["#pop", ...SHELL] });
      await ref.context().close();
    });
  }

  test.describe("reduced motion", () => {
    test.use({ reducedMotion: "reduce" });

    test("navigation settles at once", async ({ browser, page }) => {
      test.setTimeout(60_000);
      const ref = await openBoth(browser, page, "dark", "verity-empty", "reduce");
      for (const view of ["overview", "agent"]) {
        await compareMotion(ref, page, `reduced nav ${view}`, (p) => p.locator(`.ni[data-view="${view}"]`).click());
      }
      await ref.context().close();
    });
  });

  test("chain head errors leave the chips empty and the shell unchanged", async ({ browser, page }) => {
    const ref = await openBoth(browser, page, "dark", "verity-chain-error", "no-preference");
    await expect(page.locator("#blkV")).toHaveText("—");
    await expect(page.locator("#gasV")).toHaveText("—");
    await expectSameShot(ref, page, "chips error", { regions: SHELL });
    await expectSameStyles(ref, page, ["#gasChip", "#blkChip"]);
    await ref.context().close();
  });
});

// Counts the chain head reads in the mock's request log.
async function headReads(page: Page): Promise<number> {
  return (await mockCalls(page)).filter((m) => m === "GetChainHead").length;
}

// Steps the paused clock in 100 ms slices until the next chain head read starts.
async function untilNextRead(page: Page): Promise<void> {
  const start = await headReads(page);
  for (let i = 0; i < 200 && (await headReads(page)) === start; i++) await page.clock.runFor(100);
  expect(await headReads(page)).toBe(start + 1);
}

// After a read, the next one starts one interval later (plus the mock's reply latency, under 300 ms).
async function expectInterval(page: Page, ms: number): Promise<void> {
  await untilNextRead(page);
  const n = await headReads(page);
  await page.clock.runFor(ms - 400);
  expect(await headReads(page), `no read before ${ms} ms`).toBe(n);
  await page.clock.runFor(1000);
  expect(await headReads(page), `one read after ${ms} ms`).toBe(n + 1);
}

test.describe("shell behaviour", () => {
  for (const [state, ms] of [["verity-anvil", 4000], ["verity-empty", 12_000]] as const) {
    test(`the block chip reads the chain head every ${ms} ms, and not while hidden`, async ({ page }) => {
      await openPort(page, { state, theme: "dark" });
      await expect(page.locator("#blkV")).not.toHaveText("—");
      await freeze(page);
      await expectInterval(page, ms);
      await page.evaluate(() => {
        Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
        document.dispatchEvent(new Event("visibilitychange"));
      });
      const hidden = await headReads(page);
      await page.clock.runFor(3 * 12_000);
      expect(await headReads(page)).toBe(hidden);
      await page.evaluate(() => {
        Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true });
        document.dispatchEvent(new Event("visibilitychange"));
      });
      expect(await headReads(page)).toBe(hidden + 1);
    });
  }

  test("the block chip shows the chain head and the gas choice sends nothing", async ({ page }) => {
    await openPort(page, { state: "verity-empty", theme: "dark" });
    await expect(page.locator("#blkV")).toHaveText("#6,021,488");
    await expect(page.locator("#gasV")).toHaveText("—");
    await page.locator("#gasChip").dispatchEvent("click");
    await expect(page.locator("#pop.open .gasg")).toBeVisible();
    await expect(page.locator("#gasV")).toHaveText("22.4");
    const before = await mockCalls(page);
    await page.locator('#pop .gasg [data-speed="fast"]').click();
    await expect(page.locator('#pop .gasg [data-speed="fast"]')).toHaveAttribute("aria-pressed", "true");
    await page.waitForTimeout(400);
    expect(await mockCalls(page)).toEqual(before);
  });

  test("the command palette opens with the shortcut and goes to a page", async ({ page }) => {
    await openPort(page, { state: "verity-empty", theme: "dark" });
    await expect(page.locator("#snav .chat-i.on")).toHaveCount(1);
    await page.keyboard.press("ControlOrMeta+k");
    await expect(page.locator("#cmdk.open")).toBeVisible();
    await page.locator("#ckIn").fill("contacts");
    await page.keyboard.press("Enter");
    await expect(page.locator("#cmdk.open")).toHaveCount(0);
    await expect(page.locator('.ni[data-view="contacts"]')).toHaveClass(/\bon\b/);
  });

  test("the notifications tray is inert", async ({ page }) => {
    await openPort(page, { state: "verity-empty", theme: "dark" });
    await expect(page.locator("#snav .chat-i.on")).toHaveCount(1);
    await page.locator("#bellBtn").click();
    await expect(page.locator("#pop.open .nf-e")).toHaveText("You're all caught up");
    const before = await mockCalls(page);
    await page.locator('[data-nft="in"]').click();
    await expect(page.locator("#pop .nf-e")).toHaveText("No incoming transfers yet");
    await page.locator('[data-nfa="read"]').click();
    await page.locator('[data-nfa="clear"]').click();
    // These reads finish asynchronously after the shell opens; the tray buttons
    // must not add any other bridge call.
    const background = new Set(["GetChainHead", "ListWatchAlerts", "ListDocuments"]);
    const after = await mockCalls(page);
    expect(after.slice(before.length).filter((method) => !background.has(method))).toEqual([]);
  });

  test("the theme and the last view are saved through the bridge", async ({ page }) => {
    await openPort(page, { state: "verity-empty", theme: "dark" });
    await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
    await page.locator("#themeBtn").click();
    await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
    await page.locator('.ni[data-view="approvals"]').click();
    await expect.poll(async () => (await mockCalls(page)).filter((m) => m === "SetUIPreferences").length).toBe(2);
    const prefs = await page.evaluate(async () => {
      const api = (await import(/* @vite-ignore */ "/src/bridge/api.ts")) as typeof import("../../src/bridge/api");
      return api.desktopAPI.getUIPreferences();
    });
    expect(prefs).toEqual({ theme: "light", lastView: "approvals" });
  });
});
