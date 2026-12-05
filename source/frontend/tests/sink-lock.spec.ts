import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// The dev page carries the same sink lock as the native shell (cmd/desktop/shell_darwin.m) when it
// opens with ?sinklock=1. An init script probes the page and leaves the outcome in a data attribute.
async function probeSinks(page: Page, sinkLock: boolean): Promise<Record<string, string>> {
  await page.addInitScript(() => {
    const kind = (run: () => void): string => {
      try {
        run();
        return "ran";
      } catch (e) {
        return e instanceof TypeError ? e.message : "other";
      }
    };
    const probe = () => ({
      innerHTML: kind(() => {
        document.createElement("div").innerHTML = "x";
      }),
      insertAdjacentHTML: kind(() => document.createElement("div").insertAdjacentHTML("beforeend", "x")),
      onclick: kind(() => document.createElement("div").setAttribute("onclick", "x")),
      iframe: kind(() => document.createElement("iframe")),
      timer: kind(() => (window.setTimeout as (h: string) => void)("x")),
      timerFunction: kind(() => void window.setTimeout(() => undefined, 0)),
    });
    let tries = 0;
    const poll = window.setInterval(() => {
      tries += 1;
      const outcome = probe();
      // Under the lock the HTML sink throws. Without it the probe settles after the page has loaded.
      if (outcome.innerHTML === "ran" && tries < 100) return;
      window.clearInterval(poll);
      document.documentElement.dataset.sinkProbe = JSON.stringify(outcome);
    }, 20);
  });
  await gotoApp(page, "default", { sinkLock });
  const html = page.locator("html");
  await expect(html).toHaveAttribute("data-sink-probe", /.+/);
  return JSON.parse((await html.getAttribute("data-sink-probe")) ?? "{}") as Record<string, string>;
}

test("with sinklock=1 the dev page refuses raw HTML sinks, string timers and frames", async ({ page }) => {
  expect(await probeSinks(page, true)).toEqual({
    innerHTML: "innerHTML is disabled in Access Layer",
    insertAdjacentHTML: "insertAdjacentHTML is disabled in Access Layer",
    onclick: "setAttribute(onclick) is disabled in Access Layer",
    iframe: "<iframe> is disabled in Access Layer",
    timer: "setTimeout with a string is disabled in Access Layer",
    timerFunction: "ran",
  });
});

test("without sinklock=1 the lock is absent", async ({ page }) => {
  const outcome = await probeSinks(page, false);
  expect(outcome.innerHTML).toBe("ran");
  expect(outcome.iframe).toBe("ran");
});
