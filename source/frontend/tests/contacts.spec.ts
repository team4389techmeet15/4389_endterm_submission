import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

async function openContacts(page: Page) {
  await page.setViewportSize({ width: 1652, height: 1080 });
  await page.addInitScript(() => Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async (text: string) => { (window as unknown as { copied: string }).copied = text; } } }));
  await gotoApp(page, "contacts", { sinkLock: true, params: { dialogs: "accept" } });
  await page.locator('.ni[data-view="contacts"]').click();
  await expect(page.locator("#ctPane h2")).toBeVisible();
  await page.locator('[data-ksel="ct_alice"]').click();
}
const copied = (page: Page) => page.evaluate(() => (window as unknown as { copied?: string }).copied ?? "");

test("contact sections and incoming activity follow the reference", async ({ page }) => {
  await openContacts(page);
  await expect(page.locator(".ct-g", { hasText: "Favourites" })).toBeVisible();
  await expect(page.locator(".ct-g", { hasText: "Everyone else" })).toBeVisible();
  await expect(page.locator(".cp-note")).toHaveText("Splits dinners and travel.");
  await expect(page.locator(".cp-addr")).toContainText("alice.eth");
  await expect(page.locator(".cp-k > div").nth(1)).toContainText("64 USDC");
  await expect(page.locator(".cp-k > div").nth(1)).toContainText("0.1669 ETH");
  await expect(page.locator(".cp-k > div").nth(1)).toContainText("7 payments");
  await expect(page.locator(".cp-k > div").nth(2)).toContainText("they paid you");
  await expect(page.locator(".cp-table th")).toHaveText(["Asset", "Type", "Amount", "Value", "Status"]);
  await expect(page.locator(".cp-table tbody tr")).toHaveCount(7);
  await expect(page.getByRole("columnheader", {name:"Amount", exact:true})).toBeVisible();
  await expect(page.getByRole("columnheader", {name:"Value", exact:true})).toBeVisible();
  await expect(page.locator(".cp-table tbody tr").first()).toContainText("+43 USDC");
  await expect(page.getByText("Payment asset", { exact: true })).toHaveCount(0);
  await page.locator("#kQ").fill("dinners");
  await expect(page.locator(".ct-i")).toHaveCount(1);
  await page.locator("#kQ").clear();
  await page.locator("#ctPage h1").click();
  await page.waitForTimeout(400);
  await page.setViewportSize({width:1920,height:1080});
  await page.locator("main").screenshot({ path: "/tmp/verity-contacts-matched.png" });
});

test("favourite, edit, note, share and removal use contact actions", async ({ page }) => {
  await openContacts(page);
  await page.getByRole("button", { name: "Add to favourites", exact: true }).click();
  await expect(page.getByRole("button", { name: "Remove from favourites", exact: true })).toHaveAttribute("aria-pressed", "true");
  await page.getByRole("button", { name: "Edit", exact: true }).click();
  await page.locator("#kN").fill("Alice Example");
  await page.locator("#kNote").fill("Monthly dinner split");
  await page.getByRole("button", { name: "Save changes", exact: true }).click();
  await expect(page.locator("#ctPane h2")).toHaveText("Alice Example");
  await expect(page.locator(".cp-note")).toHaveText("Monthly dinner split");
  await page.locator(".cp-acts").getByRole("button", { name: "Share", exact: true }).click();
  await expect.poll(() => copied(page)).toContain("Alice Example\nalice.eth\n0x373b");
  await page.getByRole("button", { name: "Edit", exact: true }).click();
  await page.getByRole("button", { name: "Delete contact", exact: true }).click();
  await page.getByRole("button", { name: "Remove", exact: true }).click();
  await expect(page.locator('[data-ksel="ct_alice"]')).toHaveCount(0);
});

test("request links use exact amounts and the owner's address without sending", async ({ page }) => {
  await openContacts(page);
  await page.getByRole("button", { name: "Request", exact: true }).click();
  await page.getByRole("button", { name: "Create link and share", exact: true }).click();
  await expect(page.locator("#pop [role=alert]")).toBeVisible();
  await page.locator("#rqA").fill("0.010000000000000001");
  await page.getByRole("button", { name: "Create link and share", exact: true }).click();
  await expect.poll(() => copied(page)).toMatch(/^ethereum:0x[0-9a-fA-F]{40}@11155111\?value=10000000000000001$/);
  expect(await copied(page)).not.toContain("0x373b");
  await page.getByRole("button", { name: "Request", exact: true }).click();
  await page.locator("#rqA").fill("25.000001");
  await page.locator("#rqT").selectOption("USDC");
  await page.getByRole("button", { name: "Create link and share", exact: true }).click();
  await expect.poll(() => copied(page)).toContain("&uint256=25000001");
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls?: string[] }).__mockCalls ?? []);
  expect(calls.filter((c) => ["PreparePayment", "ApprovePayment", "SendChat"].includes(c))).toEqual([]);
});

test("Pay and New grant prefill the selected recipient", async ({ page }) => {
  await openContacts(page);
  await page.getByRole("button", { name: "Pay", exact: true }).click();
  await expect(page.locator("#ta")).toHaveValue("Send 0.01 ETH to 0x373b00000000000000000000000000000000dd9a");
  await page.locator('.ni[data-view="contacts"]').click();
  await page.locator('[data-ksel="ct_alice"]').click();
  await page.getByRole("button", { name: "New grant", exact: true }).click();
  await expect(page.locator("#gd-to")).toHaveValue("0x373b00000000000000000000000000000000dd9a");
});

test("activity opens chain details and restores focus after Escape", async ({ page }) => {
 await openContacts(page);
 const row=page.locator(".contact-transaction").first();
 await row.focus(); await row.press("Enter");
 await expect(page.getByRole("dialog")).toBeVisible();
 await expect(page.getByRole("dialog")).toContainText("confirmed");
 await page.getByRole("button", {name:"Copy transaction hash",exact:true}).click();
 await expect.poll(()=>copied(page)).toMatch(/^0x[a-f0-9]{64}$/);
 await page.getByRole("dialog").press("Escape");
 await expect(page.getByRole("dialog")).toHaveCount(0);
 await expect(row).toBeFocused();
});

test("contacts stack within the available desktop width", async ({ page }) => {
 await openContacts(page);
 await page.setViewportSize({width:1250,height:900});
 const list=await page.locator(".ct-list").boundingBox(), pane=await page.locator(".ct-pane").boundingBox();
 expect(list).not.toBeNull(); expect(pane).not.toBeNull();
 expect(pane!.y).toBeGreaterThanOrEqual(list!.y+list!.height);
 const overflow=await page.locator("#ctPage").evaluate((el)=>el.scrollWidth>el.clientWidth);
 expect(overflow).toBe(false);
});

test("activity shows current Chainlink USD estimates and keeps unsupported token values unavailable", async ({ page }) => {
  await openContacts(page);
  const eth = page.locator(".cp-table tbody tr").filter({ has: page.locator(".cp-token", { hasText: /^ETH$/ }) }).first();
  await expect(eth.locator("td").nth(3)).toHaveText("$71.78");
  await expect(eth.locator("td").nth(3)).toHaveAttribute("title", /Current Chainlink ETH\/USD price at block/);
  const usdc = page.locator(".cp-table tbody tr").filter({ has: page.locator(".cp-token", { hasText: /USDC$/ }) }).first();
  await expect(usdc.locator("td").nth(3)).toHaveText("—");
  await expect(page.getByText(/USD estimates use current Chainlink prices/)).toBeVisible();
  await page.screenshot({ path: "/private/tmp/verity-contact-oracle-values.png" });
});

test("an unavailable oracle does not hide contact transfers or invent USD values", async ({ page }) => {
  await gotoApp(page, "contacts", { params: { oracle: "unavailable" } });
  await page.locator('.ni[data-view="contacts"]').click();
  await page.locator('[data-ksel="ct_alice"]').click();
  await expect(page.locator(".cp-table tbody tr")).toHaveCount(7);
  await expect(page.locator(".cp-table tbody tr td:nth-child(4)")).toHaveText(Array(7).fill("—"));
});
