import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

// Account and Model come first and have no link target, so they carry no id.
const sections = [
  ["wallet", "Wallet"],
  ["private-wallet", "Private wallet"],
  ["assistant", "Models"],
  ["privacy", "Privacy"],
  ["network", "Network"],
  ["checks", "Privacy and checks"],
  ["search", "Web search"],
] as const;

// The Settings page scrolls inside .page. A section counts as landed on when something scrolled the page
// and the section's top edge then sits at the top of that scroller, or the page ran out of room to scroll
// (the last sections cannot reach the top). Without a scroll, a section that starts low in the page could
// still be in view, so being in view alone proves nothing.
async function expectLandedOn(page: Page, section: string): Promise<void> {
  await expect
    .poll(() =>
      page.evaluate((id) => {
        const target = document.getElementById(id);
        const scroller = document.querySelector(".scroller:has(#stPage)");
        if (!target || !scroller || scroller.scrollTop <= 0) {
          return false;
        }
        const atTop = target.getBoundingClientRect().top - scroller.getBoundingClientRect().top <= 24;
        const atEnd = scroller.scrollTop + scroller.clientHeight >= scroller.scrollHeight - 1;
        return atTop || atEnd;
      }, `settings-${section}`)
    )
    .toBe(true);
  await expect(page.locator(`#settings-${section}`)).toBeInViewport();
}

async function openWallet(page: Page): Promise<void> {
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
}

async function scrollToTop(page: Page): Promise<void> {
  await page.locator(".scroller:has(#stPage)").evaluate((el) => {
    el.scrollTop = 0;
  });
}

test("sections in order", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  // The private wallet card mounts once its state has loaded.
  await expect(page.locator("#settings-private-wallet")).toBeVisible();
  const ids = await page.locator('section[id^="settings-"]').evaluateAll((els) => els.map((e) => e.id));
  expect(ids).toEqual(sections.map(([id]) => `settings-${id}`));
  for (const [id, name] of sections) {
    await expect(page.locator(`#settings-${id}`).getByRole("heading", { name, exact: true, level: 2 })).toBeVisible();
  }
});

test("Open Settings from a chat error lands on its section", async ({ page }) => {
  await gotoApp(page, "detector-unavailable");
  await page.locator("#ta").fill("Hello");
  await page.locator("#ta").press("Enter");
  const alert = page.getByRole("alert").filter({ hasText: "Privacy protection is not running" });
  await expect(alert).toBeVisible();
  await alert.getByRole("button", { name: "Open Settings", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toBeVisible();
  await expectLandedOn(page, "privacy");
});

test("Open Settings from a failed reply lands on its section", async ({ page }) => {
  await gotoApp(page, "model-auth-failed");
  await page.locator("#ta").fill("Hello");
  await page.locator("#ta").press("Enter");
  await expect(page.locator(".msg-failure-title")).toContainText("rejected the API key.");
  await page.getByRole("button", { name: "Open Settings", exact: true }).click();
  await expectLandedOn(page, "assistant");
});

test("Open Settings from the Wallet page leads to the wallet browser", async ({ page }) => {
  await gotoApp(page, "no-browser");
  await openWallet(page);
  await page.getByRole("button", { name: "Reconnect", exact: true }).click();
  await expect(page.getByText("No browser is available for the wallet bridge.")).toBeVisible();
  // The wallet browser is chosen on the Wallet page, so its link stays there.
  await page.getByRole("button", { name: "Open Settings", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Wallet browser", level: 2 })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toHaveCount(0);
});

// The parts of Settings load on their own, so the page keeps growing after the link has scrolled.
// Privacy and checks sits near the end, and must still be reached once the page has filled in.
test("a linked section is reached once the page has filled in", async ({ page }) => {
  await gotoApp(page, "payment-sim-off");
  await page.locator('[data-chat="conv_gas"]').click();
  await page.getByRole("alert").filter({ hasText: "Payment checks are off." }).getByRole("button", { name: "Open Settings", exact: true }).click();
  await expect(page.locator("#settings-search").getByRole("textbox", { name: "Search address" })).toBeAttached();
  await expectLandedOn(page, "checks");
});

test("the Model card names the model in use and Change leads to Models", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  const card = page.locator("section.scard").filter({ has: page.getByRole("heading", { name: "Model", exact: true, level: 2 }) });
  await expect(card).toContainText("llama-server");
  await expect(card).toContainText("Reasoning effort");
  await card.getByRole("button", { name: "Change", exact: true }).click();
  await expect(page.locator("#settings-assistant")).toBeInViewport();
});

test("Keychain buttons and Manage models land on their sections", async ({ page }) => {
  await gotoApp(page, "keychain-locked");
  await page.getByRole("button", { name: "Review", exact: true }).click();
  await expectLandedOn(page, "security");

  await gotoApp(page, "keychain-locked");
  await page.getByRole("button", { name: "Keychain status", exact: true }).click();
  await expectLandedOn(page, "security");

  await gotoApp(page, "default");
  // The model chip opens the model picker; Cmd+K now opens the command palette.
  await expect(page.locator("#ta")).toBeVisible();
  await page.locator("#modelBtn").click();
  await page.getByRole("button", { name: "Manage models", exact: true }).click();
  await expectLandedOn(page, "assistant");
});

test("renamed labels", async ({ page }) => {
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  const label = "Show replies as they are written";
  // A local server always streams, so only a hosted choice shows the switch.
  await page.getByRole("button", { name: "Edit llama-server", exact: true }).click();
  await expect(page.getByRole("switch", { name: label })).toHaveCount(0);
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByRole("button", { name: "Add model", exact: true }).click();
  await expect(page.getByRole("switch", { name: label })).toHaveCount(0);
  await page.locator("label.preset-card").filter({ hasText: "OpenAI" }).first().click();
  await expect(page.getByRole("switch", { name: label })).toBeVisible();
  await expect(page.getByText("Wire streaming")).toHaveCount(0);

  const main = page.locator(".page");
  await expect(page.locator("#settings-network").getByText("Public Sepolia endpoint")).toBeVisible();
  await expect(main).not.toContainText("Ethereum RPC");
  await expect(main).not.toContainText("11155111");
  await expect(main).not.toContainText("31337");
});

test("duplicate controls removed", async ({ page }) => {
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  await page.getByRole("button", { name: "Add model", exact: true }).click();
  await expect(page.getByText("New model connection")).toBeVisible();
  await expect(page.getByText("Use for new chats")).toHaveCount(0);
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  await page.getByRole("button", { name: "Add network", exact: true }).click();
  await expect(page.getByText("New network")).toBeVisible();
  await expect(page.getByText("Make this the active RPC")).toHaveCount(0);
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  // The row buttons do the same jobs and stay.
  await expect(page.getByRole("button", { name: "Make default", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Make active", exact: true })).toBeVisible();
});

test("help text opens", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  const about = page.getByRole("button", { name: "About Network", exact: true });
  const note = page.getByRole("note").filter({ hasText: "publicnode" });
  await expect(note).toHaveCount(0);
  await about.click();
  await expect(about).toHaveAttribute("aria-expanded", "true");
  await expect(note).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(note).toHaveCount(0);
});

// A span may hold only phrasing content, so a heading with an info button sits in a div.
test("no heading sits inside a span", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await expect(page.locator("#settings-network").getByRole("heading", { name: "Network", level: 2 })).toBeVisible();
  await expect(page.locator("span :is(h1, h2, h3, h4)")).toHaveCount(0);
});

test("the network editor does not repeat the About Network button", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await page.getByRole("button", { name: "Add network", exact: true }).click();
  await expect(page.getByText("New network")).toBeVisible();
  await expect(page.getByRole("button", { name: "About Network", exact: true })).toHaveCount(1);
});

test("the Keychain shows only when it needs attention", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await expect(page.locator("#settings-wallet")).toBeVisible();
  await expect(page.locator("#settings-security")).toHaveCount(0);

  await gotoApp(page, "keychain-locked");
  await openSettings(page);
  const keychain = page.locator("#settings-security");
  await expect(keychain.getByRole("heading", { name: "Keychain", level: 2 })).toBeVisible();
  await expect(keychain.getByRole("button", { name: "Retry", exact: true })).toBeVisible();
});
