import { expect, test, type Page } from "@playwright/test";
import { openSettings } from "./helpers";

// discover=1 makes the mock answer discovery with Ollama on 11434, a server on 8080, and Tor on 9050.
// Port 8080 is generic, so that server is "a model server" and not named after a product.

function consoleLines(page: Page): string[] {
  const lines: string[] = [];
  page.on("console", (msg) => lines.push(msg.text()));
  return lines;
}

test("choosing Ollama in setup preserves its local endpoint and forwarding check", async ({ page }) => {
  await page.goto("/?state=first-run&shots=1&dialogs=accept&discover=1");
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await page.getByRole("button", { name: "Ollama Models pulled with Ollama", exact: true }).click();
  await expect(page.getByRole("textbox", { name: "Base URL" })).toHaveValue("http://127.0.0.1:11434/v1");
  await expect(page.getByRole("checkbox", { name: "Forwards to a remote provider" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Continue", exact: true })).toBeDisabled();
});

test("the model editor in Settings also looks", async ({ page }) => {
  await page.goto("/?state=default&shots=1&discover=1");
  await openSettings(page);
  await page.locator("#settings-assistant").getByRole("button", { name: "Add model" }).click();
  await expect(page.getByRole("list", { name: "Model servers on this Mac" }).getByText("Found Ollama on this Mac")).toBeVisible();
});

test("nothing found shows nothing", async ({ page }) => {
  await page.goto("/?state=first-run&shots=1");
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await expect(page.getByRole("list", { name: "Model servers on this Mac" })).toHaveCount(0);
});

test("Use the one already running calls setServiceMode own only on click", async ({ page }) => {
  const lines = consoleLines(page);
  await page.goto("/?state=default&shots=1&discover=1");
  await openSettings(page);
  const torRow = page.locator("#settings-checks").locator(".row").filter({ has: page.getByRole("radiogroup", { name: "Hide my IP address with Tor", exact: true }) });
  await expect(torRow).toContainText("Found Tor on this Mac at 127.0.0.1:9050.");
  // Finding it changes nothing.
  await expect(torRow.getByRole("radio", { name: "Off" })).toBeChecked();
  expect(lines.filter((l) => l.includes("service mode tor"))).toEqual([]);

  await torRow.getByRole("button", { name: "Use the one already running", exact: true }).click();
  await expect.poll(() => lines.filter((l) => l.includes("service mode tor own 127.0.0.1:9050")).length).toBe(1);
  await expect(torRow.getByRole("radio", { name: "My own" })).toBeChecked();
  await expect(torRow).not.toContainText("Found Tor on this Mac");
});
