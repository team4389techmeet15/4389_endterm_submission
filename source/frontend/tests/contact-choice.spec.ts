import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// The contact-choice scenario saves "Bob" and "Bob Smith" (src/dev/mockBackend.ts).
const BOB = { id: "contact_bob", address: "0x52908400098527886E0F7030069857D2E4169EE7" };
const BOB_SMITH = { id: "contact_bob_smith", address: "0xdE709F2102306220921060314715629080E2fb77" };
const TEXT = "Send 5 USDC to Bob";
const MOCK = "/src/dev/mockBackend.ts";

type Sent = { text: string; choices: Array<{ mention: string; contactId: string }> };

// Every SendChat request the mock received, in order. Vite serves the module the app loaded.
function sentChats(page: Page): Promise<Sent[]> {
  return page.evaluate(async (path) => (await import(/* @vite-ignore */ path)).sentChats as Sent[], MOCK);
}

async function askAboutBob(page: Page): Promise<number> {
  await gotoApp(page, "contact-choice");
  await page.locator("#chatList .chat-i").first().click();
  const composer = page.locator("#ta");
  await expect(composer).toBeVisible();
  // Count only after the saved messages replace the loading placeholders.
  await expect(page.locator("#msgs .m-u").first()).toBeVisible();
  const before = await page.locator("#msgs [data-mid]").count();
  await composer.fill(TEXT);
  await composer.press("Enter");
  await expect(page.getByRole("region", { name: "Choose a contact" })).toBeVisible();
  return before;
}

// Each button shows the full checksummed address, so two lookalike addresses with the same
// first and last digits still look different.
test("asks which Bob with label and full address", async ({ page }) => {
  await askAboutBob(page);
  const panel = page.getByRole("region", { name: "Choose a contact" });
  await expect(panel).toContainText("Bob");
  await expect(panel.getByRole("button", { name: `Bob (${BOB.address})`, exact: true })).toBeVisible();
  await expect(panel.getByRole("button", { name: `Bob Smith (${BOB_SMITH.address})`, exact: true })).toBeVisible();
  await expect(panel).toContainText(BOB.address);
  await expect(panel).toContainText(BOB_SMITH.address);
  await expect(panel.getByRole("button")).toHaveCount(3);
  await expect(panel.getByRole("button").last()).toHaveText("Someone else");
});

test("no message appears before the click", async ({ page }) => {
  const before = await askAboutBob(page);
  await expect(page.locator("#msgs [data-mid]")).toHaveCount(before);
  // The composer keeps the text, so nothing is lost while the user decides.
  await expect(page.locator("#ta")).toHaveValue(TEXT);
});

test("a choice sends the same text and clears the panel", async ({ page }) => {
  const before = await askAboutBob(page);
  const panel = page.getByRole("region", { name: "Choose a contact" });
  await panel.getByRole("button", { name: `Bob Smith (${BOB_SMITH.address})`, exact: true }).click();
  await expect(panel).toHaveCount(0);
  await expect(page.locator("#msgs .m-u").last()).toContainText(TEXT);
  expect(await page.locator("#msgs [data-mid]").count()).toBeGreaterThan(before);
  const sent = await sentChats(page);
  expect(sent.at(-1)).toEqual({ text: TEXT, choices: [{ mention: "Bob", contactId: BOB_SMITH.id }] });
  await expect(page.locator("#ta")).toHaveValue("");
});

test("Someone else sends an empty contact id", async ({ page }) => {
  await askAboutBob(page);
  const panel = page.getByRole("region", { name: "Choose a contact" });
  await panel.getByRole("button", { name: "Someone else", exact: true }).click();
  await expect(panel).toHaveCount(0);
  await expect(page.locator("#msgs .m-u").last()).toContainText(TEXT);
  const sent = await sentChats(page);
  expect(sent.at(-1)).toEqual({ text: TEXT, choices: [{ mention: "Bob", contactId: "" }] });
});

// Text typed while the panel is open is a new message, so a choice keeps it in the composer.
test("a choice keeps text typed while the panel was open", async ({ page }) => {
  await askAboutBob(page);
  const panel = page.getByRole("region", { name: "Choose a contact" });
  const composer = page.locator("#ta");
  await composer.fill("And what is my balance?");
  await panel.getByRole("button", { name: `Bob Smith (${BOB_SMITH.address})`, exact: true }).click();
  await expect(panel).toHaveCount(0);
  await expect(page.locator("#msgs .m-u").last()).toContainText(TEXT);
  await expect(composer).toHaveValue("And what is my balance?");
});
