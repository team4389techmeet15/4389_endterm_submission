import { expect, test, type Browser, type Page } from "@playwright/test";
import {
  advance,
  expectSameShot,
  expectSameStyles,
  freeze,
  MAX_DIFF_RATIO,
  openPort,
  openReference,
  referenceDir,
  VIEWPORT,
  type Theme,
} from "./harness";

// The connect card (spec 5.9) against the reference's sign-in card (#auth).
// The port drops the email and password fields, "Forgot password?", "Or log in with", Google and "Sign up",
// so the card is shorter and sits lower: its frame, title and button pass on computed styles, and the
// screenshot covers the #authBg region only, with the card hidden on both pages.
const STYLED = ["#auth", "#authBg", "#authBg path", "#authBg line", "#acard", "#acard .alogo", "#acard h1", "#acard .sub", "#aBtn"];
// Clock points after a click, compared on both pages: 0, 150 and 450 ms.
const STEPS = [0, 150, 300];

// The dot fans animate with the rAF time, and the last frame before a pause lands at a different time on each page.
// Both pages pass rAF callbacks window.__rafT when the test sets it, so both draw the same frame.
async function pinFrameTime(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const raf = window.requestAnimationFrame.bind(window);
    window.requestAnimationFrame = (cb) => raf((t) => cb((window as unknown as { __rafT?: number }).__rafT ?? t));
  });
}

async function openBoth(browser: Browser, port: Page, theme: Theme, state: string, params?: Record<string, string>): Promise<Page> {
  const ref = await (await browser.newContext({ viewport: VIEWPORT })).newPage();
  for (const page of [ref, port]) await pinFrameTime(page);
  await openReference(ref, { view: "auth", theme, webgl: false });
  await openPort(port, { state, theme, ...(params ? { params } : {}) });
  await expect(port.locator("#acard")).toBeVisible();
  await freeze(ref);
  await freeze(port);
  if (state !== "bridge-unavailable") await fillReference(ref);
  for (const page of [ref, port]) await advance(page, 1000);
  return ref;
}

// The port's button is ready to click; the reference's is ready once both fields are valid.
async function fillReference(ref: Page): Promise<void> {
  await ref.locator("#email").fill("alex@example.com");
  await ref.locator("#pw").fill("correct horse");
}

// Reads one canvas's pixels.
function canvasPixels(page: Page, id: string): Promise<number[]> {
  return page.evaluate((cid) => {
    const c = document.getElementById(cid) as HTMLCanvasElement;
    return Array.from(c.getContext("2d")!.getImageData(0, 0, c.width, c.height).data);
  }, id);
}

// Fails when the dot fans beside the logo differ in more than MAX_DIFF_RATIO of their pixels.
async function expectSameDots(ref: Page, port: Page): Promise<void> {
  for (const page of [ref, port]) {
    await page.evaluate(() => ((window as unknown as { __rafT?: number }).__rafT = 16_000));
    await page.clock.runFor(50);
  }
  for (const id of ["dotsL", "dotsR"]) {
    const [a, b] = await Promise.all([canvasPixels(ref, id), canvasPixels(port, id)]);
    expect(b.length).toBe(a.length);
    expect(a.some((v, i) => i % 4 === 3 && v > 0), `${id} is drawn`).toBe(true);
    let diff = 0;
    for (let i = 0; i < a.length; i += 4) {
      if (Math.abs(a[i]! - b[i]!) + Math.abs(a[i + 1]! - b[i + 1]!) + Math.abs(a[i + 2]! - b[i + 2]!) + Math.abs(a[i + 3]! - b[i + 3]!) > 24) diff++;
    }
    expect(diff / (a.length / 4), `${id} differing pixel ratio`).toBeLessThanOrEqual(MAX_DIFF_RATIO);
  }
}

// Compares the background with the card hidden on both pages.
async function expectSameBackground(ref: Page, port: Page, name: string): Promise<void> {
  for (const page of [ref, port]) await page.locator("#acard").evaluate((el) => ((el as HTMLElement).style.visibility = "hidden"));
  await expectSameShot(ref, port, name, { regions: ["#authBg"] });
  for (const page of [ref, port]) await page.locator("#acard").evaluate((el) => ((el as HTMLElement).style.visibility = ""));
}

function cardTransform(page: Page): Promise<string> {
  return page.locator("#acard").evaluate((el) => {
    const transform = getComputedStyle(el).transform;
    return transform === "none" ? "matrix(1, 0, 0, 1, 0, 0)" : transform;
  });
}

test.describe("connect card parity", () => {
  test.skip(!referenceDir(), "VERITY_REFERENCE_DIR is not set");

  for (const theme of ["dark", "light"] as const) {
    test(`frame, background, dots and title in ${theme}`, async ({ browser, page }) => {
      test.setTimeout(90_000);
      const ref = await openBoth(browser, page, theme, "verity-disconnected");
      await expectSameStyles(ref, page, STYLED);
      await expectSameDots(ref, page);
      await expectSameBackground(ref, page, `connect-bg-${theme}`);
    });
  }

  test("loading state", async ({ browser, page }) => {
    test.setTimeout(90_000);
    // A long opms keeps the port waiting for the browser page; the reference needs valid fields to start.
    const ref = await openBoth(browser, page, "dark", "verity-disconnected", { opms: "600000" });
    for (const p of [ref, page]) await p.locator("#aBtn").click();
    await expect(page.locator("#aBtn")).toHaveClass(/busy/);
    let at = 0;
    for (const step of STEPS) {
      at += step;
      for (const p of [ref, page]) await advance(p, step, at);
      await expectSameStyles(ref, page, ["#aBtn", "#aBtn .sp", "#acard"]);
    }
  });

  test("error shake", async ({ browser, page }) => {
    test.setTimeout(90_000);
    // The bridge-unavailable scenario refuses the click as the reference refuses empty fields: grey button, shake.
    const ref = await openBoth(browser, page, "dark", "bridge-unavailable");
    await expectSameStyles(ref, page, ["#aBtn"]);
    // The port marks its refused button aria-disabled, which Playwright treats as disabled.
    for (const p of [ref, page]) await p.locator("#aBtn").click({ force: true });
    await expect(page.locator("#acard")).toHaveClass(/shake/);
    let at = 0;
    for (const step of STEPS) {
      at += step;
      for (const p of [ref, page]) await advance(p, step, at);
      await expectSameStyles(ref, page, ["#acard"]);
      expect(await cardTransform(page), `shake at ${at} ms`).toBe(await cardTransform(ref));
      if (at === 150) expect(await cardTransform(page)).not.toBe("matrix(1, 0, 0, 1, 0, 0)");
    }
  });
});
