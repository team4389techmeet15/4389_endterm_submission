import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

const FORWARDS = "Forwards to a remote provider";

async function openModelEditor(page: Page): Promise<void> {
  await gotoApp(page, "default");
  await openSettings(page);
  await page.locator("#settings-assistant").getByRole("button", { name: "Add model" }).click();
  await expect(page.getByRole("heading", { name: "New model connection" })).toBeVisible();
}

async function choosePreset(page: Page, name: string): Promise<void> {
  // The radio inputs are visually hidden, so the card's label takes the click.
  await page.locator("label.preset-card").filter({ hasText: name }).first().click();
}

test("checkbox only for a loopback URL", async ({ page }) => {
  await openModelEditor(page);
  const forwards = page.getByRole("checkbox", { name: FORWARDS });
  const endpoint = page.locator("#ed-endpoint");
  const streaming = page.getByRole("switch", { name: "Show replies as they are written" });

  // llama-server on 127.0.0.1 is the default preset.
  await expect(forwards).toBeVisible();
  await expect(endpoint).toContainText("Local");
  // A local server always streams, so the switch is hidden.
  await expect(streaming).toHaveCount(0);

  // Marked, the server is treated as hosted: it leaves the Mac and streams only on request.
  await forwards.check();
  await expect(endpoint).toContainText("Hosted");
  await expect(streaming).not.toBeChecked();
  await forwards.uncheck();
  await expect(endpoint).toContainText("Local");

  await choosePreset(page, "OpenAI");
  await expect(forwards).toHaveCount(0);

  // A local preset's address can be edited; the checkbox follows the address.
  await choosePreset(page, "LM Studio");
  const url = page.getByRole("textbox", { name: "Base URL" });
  await url.fill("https://llm.example.net/v1");
  await expect(forwards).toHaveCount(0);
  await url.fill("http://127.0.0.1:4000/v1");
  await expect(forwards).toBeVisible();
  await url.fill("http://[::1]:4000/v1");
  await expect(forwards).toBeVisible();
});

// First-run setup with a local server, marked or not, then the chat it leads to.
async function setUpAndChat(page: Page, marked: boolean): Promise<void> {
  await page.goto("/?state=first-run&shots=1&dialogs=accept");
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await page.getByRole("button", { name: "llama.cpp Local llama-server", exact: true }).click();
  if (marked) {
    await page.getByRole("checkbox", { name: FORWARDS }).check();
  }
  await page.getByRole("textbox", { name: "Model ID" }).fill("qwen2.5-1.5b-instruct-q4_k_m.gguf");
  await expect(page.getByText("Model completion verified")).toBeVisible();
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  if (marked) {
    // A marked server gets the hosted rules, so setup adds the privacy step.
    await page.getByRole("button", { name: "Continue", exact: true }).click();
  }
  // The network is the last step since the wallet step moved to the connect card (spec 5.9).
  await page.getByRole("button", { name: "Skip for now" }).click();
}

for (const [marked, scope] of [[true, "Hosted"], [false, "Local"]] as const) {
  test(`sidebar shows a ${marked ? "marked" : "plain"} chat as ${scope}`, async ({ page }) => {
    await setUpAndChat(page, marked);
    const row = page.locator("#chatList .chat-i").first();
    await expect(row).toContainText(scope);
    await expect(row).toHaveAttribute("data-dest", scope.toLowerCase());
    await expect(page.locator("#composer-destination")).toHaveClass("visually-hidden");
    await expect(page.locator("#composer-destination")).toHaveAttribute("title", new RegExp(`^${scope} destination:`));
  });
}

// Go decides local or hosted from the address, not from the preset (internal/app/settings.go).
test("a server on this Mac at another port is saved as local", async ({ page }) => {
  await page.goto("/?state=default&shots=1&dialogs=accept");
  await openSettings(page);
  await page.locator("#settings-assistant").getByRole("button", { name: "Add model" }).click();
  await choosePreset(page, "LM Studio");
  await page.getByRole("textbox", { name: "Base URL" }).fill("http://127.0.0.1:4000/v1");
  await page.getByRole("textbox", { name: "Model ID" }).fill("local-model");
  await page.getByRole("textbox", { name: "Name" }).last().fill("Gateway on this Mac");
  await expect(page.getByText("Model completion verified")).toBeVisible();
  await page.getByRole("button", { name: "Activate", exact: true }).click();
  const row = page.locator("#settings-assistant .row").filter({ hasText: "Gateway on this Mac" });
  await expect(row).toContainText("Local");
  await expect(row).not.toContainText("Hosted");
});
