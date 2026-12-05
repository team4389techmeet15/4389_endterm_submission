import { expect, test } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

test("switches the bundled chain to a mainnet copy through secure capture", async ({ page }) => {
  await gotoApp(page, "localnet-active");
  await openSettings(page);
  const network = page.locator("#settings-network");
  const start = network.getByRole("button", { name: "Use mainnet copy" });

  await start.click();
  const prompt = page.getByRole("alertdialog", { name: "Enter Archive RPC URL" });
  await prompt.getByRole("button", { name: "Cancel" }).click();
  await expect(start).toBeEnabled();
  await expect(network.getByRole("heading", { name: "Add the mainnet copy to MetaMask" })).toHaveCount(0);

  await start.click();
  await prompt.getByRole("textbox").fill("https://archive.example/mock-path");
  await prompt.getByRole("button", { name: "Capture" }).click();
  await page.getByRole("alertdialog", { name: "Start mainnet copy?" }).getByRole("button", { name: "Start" }).click();
  const setup = network.getByRole("region", { name: "Add the mainnet copy to MetaMask" });
  await expect(setup).toContainText("http://127.0.0.1:51234");
  await expect(setup).toContainText("31337");
  await expect(setup).toContainText("test funds");
  await expect(setup).toContainText("one at a time");
  await expect(setup).not.toContainText("Delete activity and nonce data");
  await expect(network).not.toContainText("archive.example");

  const plain = network.getByRole("button", { name: "Use plain local network" });
  const returnPrompt = page.getByRole("alertdialog", { name: "Return to the plain local network?" });
  await plain.click();
  await returnPrompt.getByRole("button", { name: "Cancel" }).click();
  await expect(plain).toBeEnabled();
  await expect(setup).toBeVisible();

  await plain.click();
  await returnPrompt.getByRole("button", { name: "Switch" }).click();
  await expect(setup).toHaveCount(0);
  await expect(start).toBeEnabled();
});

test("offers MetaMask recovery steps when a saved copy restarts", async ({ page }) => {
  await gotoApp(page, "mainnet-copy-restarted");
  await openSettings(page);
  const setup = page.getByRole("region", { name: "Add the mainnet copy to MetaMask" });
  await expect(setup).toContainText("http://127.0.0.1:52345");
  await expect(setup).toContainText("31337");
  await expect(setup).toContainText("Delete activity and nonce data");
});
