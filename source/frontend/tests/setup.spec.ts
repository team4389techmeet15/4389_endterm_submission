import { expect, test, type Page } from "@playwright/test";

const FORWARDS = "Forwards to a remote provider";
const SKIP_NETWORK = "Without a network, the assistant cannot read balances or make payments.";

// First-run setup on a mock scenario, after the wallet connected (spec 5.9). dialogs=accept answers every simulated system dialog.
async function openSetup(page: Page, state = "first-run", dialogs = "accept"): Promise<void> {
  await page.goto(`/?state=${state}&shots=1&dialogs=${dialogs}`);
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
}

// A local llama-server, or the same server marked as forwarding to a hosted provider.
async function activateModel(page: Page, hosted: boolean): Promise<void> {
  await page.getByRole("button", { name: "llama.cpp Local llama-server", exact: true }).click();
  if (hosted) {
    await page.getByRole("checkbox", { name: FORWARDS }).check();
  }
  await page.getByRole("textbox", { name: "Model ID" }).fill("qwen2.5-1.5b-instruct-q4_k_m.gguf");
  await expect(page.getByText("Model completion verified")).toBeVisible();
  await page.getByRole("button", { name: "Continue", exact: true }).click();
}

function stepTitles(page: Page) {
  return page.getByRole("list", { name: "Setup steps" }).locator(".step-title");
}

test("local model gives two steps", async ({ page }) => {
  await openSetup(page);
  await activateModel(page, false);
  await expect(page.getByRole("heading", { name: "Pick a network", level: 2 })).toBeVisible();
  await expect(stepTitles(page)).toHaveText(["Assistant", "Network"]);
  await page.screenshot({ path: "/private/tmp/verity-setup-network.png" });
  await expect(page.getByText("Protect hosted chats")).toHaveCount(0);
});

test("hosted model adds the privacy step with no switch", async ({ page }) => {
  await openSetup(page);
  await activateModel(page, true);
  await expect(page.getByRole("heading", { name: "Protect hosted chats", level: 2 })).toBeVisible();
  await expect(stepTitles(page)).toHaveText(["Assistant", "Privacy", "Network"]);
  // Hosted chats always use protection, so there is nothing to turn on.
  await expect(page.getByRole("switch")).toHaveCount(0);
  await expect(page.getByText("Protect names in hosted chats")).toBeVisible();
});

test("the privacy step shows protection starting by itself until it is ready", async ({ page }) => {
  const modes: string[] = [];
  page.on("console", (msg) => {
    const m = /service mode (\w+) (\w+)/.exec(msg.text());
    if (m) {
      modes.push(`${m[1]} ${m[2]}`);
    }
  });
  await openSetup(page);
  await activateModel(page, true);
  const state = page.getByRole("status").filter({ hasText: "Privacy protection" });
  await expect(state).toContainText("Starting");
  await expect(state).toContainText("Ready", { timeout: 8000 });
  // The app turned it on when the hosted model was activated; the page asked for nothing.
  expect(modes).toEqual([]);
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Pick a network", level: 2 })).toBeVisible();
});

test("network step has no address field", async ({ page }) => {
  await openSetup(page);
  await activateModel(page, false);
  const card = page.getByRole("region", { name: "Pick a network" });
  await expect(card.getByRole("list", { name: "Network presets" })).toBeVisible();
  await expect(card.getByRole("textbox")).toHaveCount(0);
  await expect(card.getByRole("radio", { checked: true })).toHaveCount(0);
});

test("skip text is exact and skipping the network opens the app", async ({ page }) => {
  await openSetup(page);
  await activateModel(page, false);
  await expect(page.getByText(SKIP_NETWORK, { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Skip for now", exact: true }).click();
  await expect(page.locator("#side")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Connect a wallet" })).toHaveCount(0);
});

test("local test network shows MetaMask steps with port and 31337", async ({ page }) => {
  await openSetup(page, "first-run-localnet");
  await activateModel(page, false);
  await page.getByRole("button", { name: "Use Local test network (this Mac)", exact: true }).click();
  const steps = page.getByRole("region", { name: "Add the local test network to MetaMask" });
  await expect(steps).toContainText("http://127.0.0.1:51234");
  await expect(steps).toContainText("31337");
  await expect(steps).toContainText("If you reset the local test network later, also clear MetaMask's activity for it");
  await expect(steps.getByRole("button", { name: "Copy rpc url" })).toBeVisible();
  // The hint and Back share one line, and Back returns to the network list first.
  const foot = page.locator(".fr-foot");
  const [back, hint] = [await foot.getByRole("button", { name: "Back" }).boundingBox(), await foot.locator(".hint").boundingBox()];
  expect(Math.abs(back!.y + back!.height / 2 - (hint!.y + hint!.height / 2))).toBeLessThan(1.5);
  await foot.getByRole("button", { name: "Back" }).click();
  await expect(page.getByRole("button", { name: "Use Local test network (this Mac)", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Pick a network" })).toBeVisible();
});

test("assistant picker matches the reference groups and requires an explicit provider", async ({ page }) => {
  await page.setViewportSize({ width: 1108, height: 800 });
  await openSetup(page);
  await expect(page.locator(".pgrp")).toHaveCount(3);
  await expect(page.locator(".pcard")).toHaveCount(14);
  await expect(page.getByRole("button", { name: "Continue", exact: true })).toBeDisabled();
  await expect(page.getByRole("textbox", { name: "Model ID" })).toHaveCount(0);
  await page.locator("#acard").evaluate(async (el) => { await Promise.all(el.getAnimations().map((a) => a.finished)); });
  await page.screenshot({ path: "/private/tmp/verity-setup-providers.png" });
  await page.getByRole("button", { name: "OpenAI OpenAI API", exact: true }).click();
  await expect(page.getByRole("heading", { name: "OpenAI", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Continue", exact: true })).toBeDisabled();
  await page.getByRole("button", { name: "← All providers", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await page.setViewportSize({ width: 375, height: 600 });
  const last = page.getByRole("button", { name: "OpenRouter Sign in, no key to copy", exact: true });
  await last.scrollIntoViewIfNeeded();
  await expect(last).toBeInViewport();
  await expect(page.locator(".fr-foot")).toBeInViewport();
  expect(await page.locator(".fr-body").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
});
