import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// The Chats list in the sidebar (src/views/Sidebar.tsx) on the mock "ready" scenario.
const ROW = '#chatList .chat-i[data-chat="conv_6963"]';
// The undo toast lasts 5.2 s (an action toast), then its exit takes 260 ms.
const EXPIRY_MS = 5200 + 260 + 1000;

function mockCalls(page: Page, method: string): Promise<number> {
  return page.evaluate((m) => ((window as unknown as { __mockCalls?: string[] }).__mockCalls ?? []).filter((x) => x === m).length, method);
}

async function open(page: Page): Promise<void> {
  await page.clock.install();
  await gotoApp(page, "ready");
  await expect(page.locator(ROW)).toBeVisible();
}

test("Undo after delete keeps the chat and sends no delete", async ({ page }) => {
  await open(page);
  await page.locator(`${ROW} .x`).click();
  const undo = page.locator(".toast").filter({ hasText: "Chat deleted" }).getByRole("button", { name: "Undo" });
  await undo.click();
  await expect(page.locator(ROW)).toBeVisible();
  await page.clock.runFor(EXPIRY_MS);
  await expect(page.locator(ROW)).toBeVisible();
  expect(await mockCalls(page, "DeleteConversation")).toBe(0);
});

test("a delete commits once when its toast expires, with one toast", async ({ page }) => {
  await open(page);
  await page.locator(`${ROW} .x`).click();
  await expect(page.locator(".toast")).toHaveCount(1);
  await expect(page.locator(ROW)).toHaveCount(0);
  await page.clock.runFor(EXPIRY_MS);
  await expect.poll(() => mockCalls(page, "DeleteConversation")).toBe(1);
  // Let the mock answer (its latency is under 300 ms); a second toast would show now, within its 2.6 s.
  // The count is read once, because the clock keeps running and would expire a second toast during a retry.
  await page.clock.runFor(500);
  expect(await page.getByText("Conversation deleted.").count()).toBe(0);
  await expect(page.locator(".toast")).toHaveCount(0);
  await page.clock.runFor(EXPIRY_MS);
  expect(await mockCalls(page, "DeleteConversation")).toBe(1);
  await expect(page.locator(ROW)).toHaveCount(0);
});

test("Delete and Cmd+Backspace on a focused row delete it", async ({ page }) => {
  await open(page);
  await page.locator(ROW).focus();
  await page.keyboard.press("Delete");
  await expect(page.locator(".toast").filter({ hasText: "Chat deleted" })).toBeVisible();
  await expect(page.locator(ROW)).toHaveCount(0);

  const other = '#chatList .chat-i[data-chat="conv_plan"]';
  await page.locator(other).focus();
  await page.keyboard.press("ControlOrMeta+Backspace");
  await expect(page.locator(other)).toHaveCount(0);
});

test("F2 renames a chat: Enter saves and Escape cancels", async ({ page }) => {
  await open(page);
  await page.locator(ROW).focus();
  await page.keyboard.press("F2");
  const field = page.getByRole("textbox", { name: "Conversation name" });
  await field.fill("Wallet discovery notes");
  await field.press("Enter");
  await expect(page.locator(ROW)).toContainText("Wallet discovery notes");

  await page.locator(ROW).focus();
  await page.keyboard.press("F2");
  await field.fill("Thrown away");
  await field.press("Escape");
  await expect(page.locator(ROW)).toContainText("Wallet discovery notes");
  expect(await mockCalls(page, "RenameConversation")).toBe(1);
});

test("a double-click on the title renames a chat", async ({ page }) => {
  await open(page);
  await page.locator(`${ROW} .t`).dblclick();
  const field = page.getByRole("textbox", { name: "Conversation name" });
  await field.fill("Renamed by mouse");
  await field.press("Enter");
  await expect(page.locator(ROW)).toContainText("Renamed by mouse");
});

test("only the chat waiting for compaction shows its status", async ({ page }) => {
  await gotoApp(page, "ready");
  await page.locator(ROW).click();
  await page.evaluate(async (path) => {
    const { desktopAPI }: typeof import("../src/bridge/api") = await import(/* @vite-ignore */ path);
    const send = desktopAPI.sendChat;
    const host = window as Window & { releaseTestChat?: () => void };
    desktopAPI.sendChat = async (request) => {
      await new Promise<void>((resolve) => { host.releaseTestChat = resolve; });
      return send(request);
    };
  }, "/src/bridge/api.ts");
  await page.locator("#ta").fill("Tell me about gas");
  await page.locator("#send").click();
  await page.waitForFunction(() => typeof (window as Window & { releaseTestChat?: () => void }).releaseTestChat === "function");

  const status = page.getByRole("status").filter({ hasText: "Compacting earlier messages" });
  const notice = (conversationId: string, active: boolean) => page.evaluate((payload) => {
    const host = window as Window & { __alReceiveNotice: (notice: unknown) => void };
    host.__alReceiveNotice({ kind: "chat.compacting", payload });
  }, { conversationId, active });
  await notice("conv_gas", true);
  await expect(status).toHaveCount(0);
  await notice("conv_6963", true);
  await expect(status).toBeVisible();
  await notice("conv_6963", false);
  await expect(status).toHaveCount(0);
  await page.evaluate(() => (window as Window & { releaseTestChat: () => void }).releaseTestChat());
});
