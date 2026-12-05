import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// Reads the mock request journal to distinguish browsing from payment actions.
function calls(page: Page): Promise<string[]> {
  return page.evaluate(() => [...((window as unknown as { __mockCalls?: string[] }).__mockCalls ?? [])]);
}

test("wallet masks its balance, copies a receiving address, and opens chat without signing", async ({ page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async (text: string) => {
      (window as unknown as { copied: string }).copied = text;
    } } });
  });
  await gotoApp(page, "balance", { sinkLock: true });
  await page.locator('#ava').click();
  await expect(page.getByText("•••• ••••", { exact: true })).toBeVisible();
  await expect(page.getByText("0.4821", { exact: true })).toHaveCount(0);
  await page.getByRole("button", { name: "Reveal wallet balance", exact: true }).hover();
  await expect(page.getByText("0.4821", { exact: true })).toBeVisible();
  await page.locator("#wlPage h1").hover();
  await page.getByRole("button", { name: "Hide wallet balance", exact: true }).hover();
  await expect(page.getByText("0.4821", { exact: true })).toHaveCount(0);
  await page.getByRole("button", { name: "Reveal wallet balance", exact: true }).press("Enter");
  await expect(page.getByText("0.4821", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Receive", exact: true }).click();
  await expect.poll(() => page.evaluate(() => (window as unknown as { copied?: string }).copied)).toMatch(/^0x[0-9a-fA-F]{40}$/);
  await page.locator('.wl-bacts').getByRole("button", { name: "Send", exact: true }).click();
  await expect(page.locator("#chatScroll")).toBeVisible();
  await expect(page.locator("#ta")).toHaveValue("Send 0.01 ETH to ");
  expect((await calls(page)).filter((m) => ["ApprovePayment", "PreparePayment", "SendChat", "ConnectWallet"].includes(m))).toEqual([]);
});

test("overview lists transactions with filters, fees and a statement export", async ({ page }) => {
  const statements: string[] = [];
  page.on("console", (msg) => { if (msg.text().startsWith("statement ")) statements.push(msg.text()); });
  await gotoApp(page, "balance", { sinkLock: true });
  await page.locator('.ni[data-view="overview"]').click();
  const table = page.locator("#txSec tbody");
  // Three watched transfers (the zero-value envelope of the USDC transfer folds into it, carrying its fee) and two app payments.
  await expect(table.locator("tr")).toHaveCount(5);
  await expect(table.locator("tr", { hasText: "Bob" })).toContainText("$117.28");
  const sent = table.locator("tr", { hasText: "Morpho Blue" });
  await expect(sent).toContainText("Sent");
  await expect(sent).toContainText("−5 USDC");
  await expect(sent).toContainText("0.000021");
  await expect(page.locator("#txSec")).toContainText("5 total · 2 in · 3 out · 0.000021 ETH fees");
  await page.locator("#txSec .dd").nth(1).locator(".ddb").click();
  await page.locator("#txSec .ddm").getByRole("button", { name: "Arbitrum Sepolia", exact: true }).click();
  await expect(table.locator("tr")).toHaveCount(1);
  await expect(table).toContainText("+0.02 ETH");
  await page.locator("#txSec .dd").nth(1).locator(".ddb").click();
  await page.locator("#txSec .ddm").getByRole("button", { name: "All networks", exact: true }).click();
  await page.locator("#txQ").fill("morpho");
  await expect(table.locator("tr")).toHaveCount(1);
  await page.getByRole("button", { name: "Download PDF" }).click();
  await expect(page.getByText("Statement opened in Preview. Save it from there.")).toBeVisible();
  expect(statements).toEqual(["statement [1] []"]);
});

test("payment drawer keeps its review when closed and never approves on navigation", async ({ page }) => {
  await gotoApp(page, "payment", { sinkLock: true, params: { dialogs: "accept" } });
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.locator(".app")).toHaveClass(/xp-open/);
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await page.locator(".review-details > summary").click();
  await expect(page.getByRole("list", { name: "Calls your wallet will sign" })).toBeVisible();
  await page.getByRole("button", { name: "Close payment review" }).click();
  await expect(page.locator("#xpane")).toHaveAttribute("inert", "");
  await page.locator(".txmini.ask").first().click();
  await expect(page.getByRole("list", { name: "Calls your wallet will sign" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.locator(".txmini.ask").first()).toBeFocused();
  const methods = await calls(page);
  expect(methods.filter((m) => m === "PreparePayment")).toHaveLength(1);
  expect(methods.filter((m) => ["ApprovePayment", "PayDraftWithGrant"].includes(m))).toEqual([]);
});

test("receipt copying excludes private notes and Escape returns focus", async ({ page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async (text: string) => {
      (window as unknown as { copied: string }).copied = text;
    } } });
  });
  await gotoApp(page, "wallet-receipt", { sinkLock: true });
  await page.locator('.ni[data-view="overview"]').click();
  const row = page.locator("#txSec tbody tr").filter({ hasText: "Bob" });
  await row.click();
  const dialog = page.getByRole("dialog", { name: "Payment receipt" });
  const viewport = page.viewportSize()!;
  expect(await dialog.boundingBox()).toMatchObject({ x: 0, y: 0, width: viewport.width, height: viewport.height });
  await expect(dialog).toContainText("Synthetic local note");
  await dialog.getByRole("button", { name: "Copy receipt", exact: true }).click();
  const copied = await page.evaluate(() => (window as unknown as { copied: string }).copied);
  expect(copied).toContain("Status: confirmed");
  expect(copied).toContain("Actual fee: 420000000000000 wei");
  expect(copied).toContain("Fee changed in wallet");
  expect(copied).not.toContain("Synthetic local note");
  await dialog.getByRole("checkbox", { name: "Include private note in the downloaded and copied receipt" }).check();
  await dialog.getByRole("button", { name: "Copy receipt", exact: true }).click();
  const withNote = await page.evaluate(() => (window as unknown as { copied: string }).copied);
  expect(withNote).toContain("Private note: Synthetic local note");
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(row).toBeFocused();
});
