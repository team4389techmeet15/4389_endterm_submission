import { expect, type Page } from "@playwright/test";
import fs from "node:fs";
import path from "node:path";
import { gotoApp } from "../helpers";
import { FIXED_TIME, MAX_DIFF_RATIO, VIEWPORT } from "./constants";

export { FIXED_TIME, MAX_DIFF_RATIO, VIEWPORT };

export type Theme = "dark" | "light";
export type RefView = "agent" | "overview" | "approvals" | "contacts" | "wallet" | "settings";

export type ShotOptions = { animations?: "disabled" | "allow"; regions?: string[] };
export type ReferenceOptions = { view: RefView | "auth"; theme: Theme; name?: string; webgl?: boolean };

// Below 25 s, when the reference's demo generator fires its first simulated incoming transfer.
const FREEZE_OFFSET_MS = 15_000;
const REFERENCE_ORIGIN = "http://verity.ref";
const MIME: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".woff2": "font/woff2",
};
const STYLE_PROPERTIES = [
  "color",
  "background-color",
  "font-family",
  "font-size",
  "font-weight",
  "letter-spacing",
  "border-radius",
  "box-shadow",
  "transition",
  "animation-name",
  "animation-duration",
  "animation-timing-function",
];

// Returns the reference directory from VERITY_REFERENCE_DIR, or null when it is unset or has no index.html.
export function referenceDir(): string | null {
  const dir = process.env.VERITY_REFERENCE_DIR;
  if (!dir || !fs.existsSync(path.join(dir, "index.html"))) return null;
  return dir;
}

// Serves the reference directory from disk under a fake origin.
async function serveReference(page: Page, dir: string): Promise<void> {
  await page.route(`${REFERENCE_ORIGIN}/**`, async (route) => {
    const pathname = decodeURIComponent(new URL(route.request().url()).pathname);
    const file = path.join(dir, pathname === "/" ? "index.html" : pathname);
    if (!file.startsWith(dir + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) {
      await route.fulfill({ status: 404, body: "not found" });
      return;
    }
    const contentType = MIME[path.extname(file)] ?? "application/octet-stream";
    await route.fulfill({ status: 200, contentType, body: fs.readFileSync(file) });
  });
}

// Seeds Math.random, theme, session, name and view before the page scripts run.
async function seedReferenceState(page: Page, view: RefView | "auth", theme: Theme, name: string): Promise<void> {
  await page.addInitScript(
    ({ view, theme, name, FIXED_TIME }) => {
      let a = 4242;
      Math.random = () => {
        a = (a + 0x6d2b79f5) | 0;
        let t = Math.imul(a ^ (a >>> 15), 1 | a);
        t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
        return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
      };
      const set = (k: string, v: unknown) => localStorage.setItem("verity3." + k, JSON.stringify(v));
      const state = { name: "", email: "", theme, effort: "balanced", net: "sepolia", wallet: true, watch: "", walletAt: 0 };
      if (view !== "auth") {
        Object.assign(state, { name, email: "alex@example.com", walletAt: FIXED_TIME });
        set("session", true);
        set("view", view);
      }
      set("state", state);
      if (navigator.serviceWorker) {
        navigator.serviceWorker.getRegistrations().then((rs) => rs.forEach((r) => r.unregister()));
        Object.defineProperty(navigator, "serviceWorker", { value: undefined, configurable: true });
      }
    },
    { view, theme, name, FIXED_TIME },
  );
}

// Makes WebGL unavailable, so the reference draws its flat fallbacks (logo, card) instead of the metal render.
async function disableWebGL(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const getContext = HTMLCanvasElement.prototype.getContext;
    HTMLCanvasElement.prototype.getContext = function (this: HTMLCanvasElement, type: string, ...rest: unknown[]) {
      if (/^(webgl2?|experimental-webgl)$/.test(type)) return null;
      return (getContext as (...a: unknown[]) => unknown).call(this, type, ...rest);
    } as typeof HTMLCanvasElement.prototype.getContext;
  });
}

// Opens the reference design in a given view and theme with a paused clock and seeded randomness.
// The clock is paused before load, so timers and frames that draw from Math.random run in the same order on every load.
export async function openReference(page: Page, opts: ReferenceOptions): Promise<void> {
  const dir = referenceDir();
  if (!dir) throw new Error("VERITY_REFERENCE_DIR is not set");
  await serveReference(page, path.resolve(dir));
  await seedReferenceState(page, opts.view, opts.theme, opts.name ?? "Alex");
  if (opts.webgl === false) await disableWebGL(page);
  await page.clock.install({ time: FIXED_TIME });
  await page.clock.pauseAt(FIXED_TIME + 1);
  await page.goto(`${REFERENCE_ORIGIN}/index.html`);
}

// Opens the port on a mock scenario with a fixed clock; params adds more mock query parameters, such as opms.
export async function openPort(page: Page, opts: { state: string; theme: Theme; params?: Record<string, string> }): Promise<void> {
  await page.clock.install({ time: FIXED_TIME });
  await gotoApp(page, opts.state, { sinkLock: true, params: { ...opts.params, theme: opts.theme } });
}

// Pauses the clock and waits for web fonts so screenshots are stable.
export async function freeze(page: Page): Promise<void> {
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  await page.clock.pauseAt(FIXED_TIME + FREEZE_OFFSET_MS);
}

type Clip = { x: number; y: number; width: number; height: number };

// Takes a screenshot, of the whole page or of one clip; by default CSS animations are settled and the caret is hidden.
export function shot(page: Page, opts: ShotOptions & { clip?: Clip } = {}): Promise<Buffer> {
  return page.screenshot({ animations: opts.animations ?? "disabled", caret: "hide", clip: opts.clip });
}

// Returns the box of the first element that matches a selector, rounded to whole pixels.
async function regionBox(page: Page, selector: string): Promise<Clip> {
  const box = await page.locator(selector).first().boundingBox();
  if (!box) throw new Error(`region ${selector} is not rendered`);
  return { x: Math.round(box.x), y: Math.round(box.y), width: Math.round(box.width), height: Math.round(box.height) };
}

// Moves the paused clock forward by ms and pins every CSS animation and transition to pinAt (default ms) after the trigger.
// Pass the time since the trigger as pinAt when stepping, so the JS clock and the CSS time agree.
export async function advance(page: Page, ms: number, pinAt = ms): Promise<void> {
  await page.clock.runFor(ms);
  await page.evaluate((t) => {
    document.getAnimations().forEach((a) => {
      a.pause();
      a.currentTime = t;
    });
  }, pinAt);
}

// Counts pixels that differ between two PNGs by decoding them in a scratch page.
async function diffRatio(page: Page, a: Buffer, b: Buffer): Promise<number> {
  const scratch = await page.context().newPage();
  try {
    return await scratch.evaluate(
      async ([x, y]) => {
        const pixels = async (b64: string) => {
          const bmp = await createImageBitmap(await (await fetch("data:image/png;base64," + b64)).blob());
          const c = new OffscreenCanvas(bmp.width, bmp.height);
          const ctx = c.getContext("2d")!;
          ctx.drawImage(bmp, 0, 0);
          return ctx.getImageData(0, 0, bmp.width, bmp.height);
        };
        const [p, q] = [await pixels(x), await pixels(y)];
        if (p.width !== q.width || p.height !== q.height) return 1;
        let diff = 0;
        for (let i = 0; i < p.data.length; i += 4) {
          const d = Math.abs(p.data[i] - q.data[i]) + Math.abs(p.data[i + 1] - q.data[i + 1]) + Math.abs(p.data[i + 2] - q.data[i + 2]);
          if (d > 24) diff++;
        }
        return diff / (p.width * p.height);
      },
      [a.toString("base64"), b.toString("base64")],
    );
  } finally {
    await scratch.close();
  }
}

// Fails when the port screenshot differs from the reference screenshot by more than MAX_DIFF_RATIO.
// With regions, each selector's box is compared on its own: it must sit at the same place on both pages,
// and its own differing ratio must stay within MAX_DIFF_RATIO.
export async function expectSameShot(ref: Page, port: Page, name: string, opts: ShotOptions = {}): Promise<void> {
  if (!opts.regions) {
    const [expected, actual] = await Promise.all([shot(ref, opts), shot(port, opts)]);
    const ratio = await diffRatio(port, expected, actual);
    expect(ratio, `${name}: differing pixel ratio ${ratio}`).toBeLessThanOrEqual(MAX_DIFF_RATIO);
    return;
  }
  for (const selector of opts.regions) {
    const [refBox, portBox] = await Promise.all([regionBox(ref, selector), regionBox(port, selector)]);
    expect(portBox, `${name}: box of ${selector}`).toEqual(refBox);
    const [expected, actual] = await Promise.all([shot(ref, { ...opts, clip: refBox }), shot(port, { ...opts, clip: portBox })]);
    const ratio = await diffRatio(port, expected, actual);
    expect(ratio, `${name}: ${selector} differing pixel ratio ${ratio}`).toBeLessThanOrEqual(MAX_DIFF_RATIO);
  }
}

async function readStyles(page: Page, selectors: string[]): Promise<Record<string, Record<string, string> | null>> {
  return page.evaluate(
    ({ selectors, props }) =>
      Object.fromEntries(
        selectors.map((selector) => {
          const el = document.querySelector(selector);
          if (!el) return [selector, null];
          const cs = getComputedStyle(el);
          return [selector, Object.fromEntries(props.map((p) => [p, cs.getPropertyValue(p)]))];
        }),
      ),
    { selectors, props: STYLE_PROPERTIES },
  );
}

// Fails when any listed selector computes different style values in the port than in the reference.
export async function expectSameStyles(ref: Page, port: Page, selectors: string[]): Promise<void> {
  const [expected, actual] = await Promise.all([readStyles(ref, selectors), readStyles(port, selectors)]);
  expect(actual).toEqual(expected);
}
