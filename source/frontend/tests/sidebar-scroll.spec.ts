import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("many sessions scroll the sidebar without compressing navigation or moving the footer", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await gotoApp(page, "ready");
  const nav = page.locator("#snav");
  const overview = page.locator('.ni[data-view="overview"]');
  await expect(overview).toBeVisible();
  const originalRowHeight = await overview.evaluate((el) => el.getBoundingClientRect().height);
  const footerY = await page.locator(".sfoot").evaluate((el) => el.getBoundingClientRect().top);
  await page.evaluate(async () => {
    const { store } = await import("/src/state/app.ts");
    store.set((s) => ({ conversations: [ ...s.conversations, ...Array.from({ length: 40 }, (_, i) => ({ ...s.conversations[0]!, id: `scroll-session-${i}`, name: `Extra session ${i + 1}` })) ] }));
  });
  await expect(page.locator('[data-chat="scroll-session-39"]')).toBeAttached();
  expect(await overview.evaluate((el) => el.getBoundingClientRect().height)).toBe(originalRowHeight);
  expect(await page.locator(".sfoot").evaluate((el) => el.getBoundingClientRect().top)).toBe(footerY);
  expect(await nav.evaluate((el) => el.scrollHeight > el.clientHeight)).toBe(true);
  for (const height of [720, 560]) {
    await page.setViewportSize({ width: 1280, height });
    const last = page.locator('[data-chat="scroll-session-39"]');
    await last.scrollIntoViewIfNeeded();
    await expect(last).toBeInViewport();
    // The sections stay at the top while the chats scroll.
    await expect(overview).toBeInViewport();
    expect(await nav.evaluate((el) => el.scrollTop)).toBeGreaterThan(0);
    expect(await last.evaluate((el) => el.getBoundingClientRect().height)).toBe(originalRowHeight);
    await expect(page.locator('.sfoot .sacct-gear')).toBeInViewport();
    expect(await page.locator("#side").evaluate((el) => el.scrollHeight <= el.clientHeight)).toBe(true);
  }
  await page.screenshot({ path: "/private/tmp/verity-sidebar-scroll.png" });
});
