import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

const PUBLIC = "Public test network";
const OWN = "Your own network provider";
const LOCAL = "Local test network (this Mac)";
const PUBLIC_NOTICE =
  "publicnode.com can see your IP address and what the app looks up. Turn on Tor to hide your IP address.";
const LOCAL_NOTICE = "A private test chain on this Mac. Its ETH has no value.";

// The mock backend logs each call that saves a network, so a test can see that none ran by itself.
function recordSaves(page: Page): string[] {
  const calls: string[] = [];
  page.on("console", (msg) => {
    const m = /network save (\S+)/.exec(msg.text());
    if (m) {
      calls.push(m[1] ?? "");
    }
  });
  return calls;
}

function presets(page: Page) {
  return page.locator("#settings-network").getByRole("list", { name: "Network presets" });
}

function preset(page: Page, title: string) {
  return presets(page).getByRole("listitem").filter({ hasText: title });
}

test("presets show their disclosure text", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await expect(presets(page).getByRole("listitem")).toHaveCount(3);
  await expect(preset(page, PUBLIC)).toContainText(PUBLIC_NOTICE);
  await expect(preset(page, LOCAL)).toContainText(LOCAL_NOTICE);
  await expect(preset(page, OWN)).toContainText("through a provider you choose");
  // A preset needs no address, so the list has no field to type one into.
  await expect(presets(page).getByRole("textbox")).toHaveCount(0);
});

// A disclosure that the row cuts off with an ellipsis is not read, so each one must fit as wrapped text.
test("the disclosure text is shown whole", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  for (const [title, text] of [
    [PUBLIC, PUBLIC_NOTICE],
    [LOCAL, LOCAL_NOTICE],
    [OWN, "The provider can see your IP address"],
  ] as const) {
    const line = preset(page, title).getByText(text);
    await expect(line).toBeVisible();
    expect(await line.evaluate((el) => el.scrollWidth <= el.clientWidth), `${title} disclosure is cut off`).toBe(true);
  }
});

test("no preset is selected at first", async ({ page }) => {
  const saves = recordSaves(page);
  await gotoApp(page, "default");
  await openSettings(page);
  const list = presets(page);
  await expect(list.getByRole("listitem")).toHaveCount(3);
  await expect(list.getByRole("radio", { checked: true })).toHaveCount(0);
  await expect(list.getByText("Active", { exact: true })).toHaveCount(0);
  await expect(list.getByRole("button", { name: `Use ${PUBLIC}`, exact: true })).toBeEnabled();
  await expect(list.getByRole("button", { name: `Use ${OWN}`, exact: true })).toBeEnabled();
  await expect(page.locator("#settings-network").getByText("No network is active.")).toBeVisible();
  // The service status arrives after the page has loaded, so a call made on load would be logged by now.
  await expect(preset(page, LOCAL)).toContainText("The local test network is off.");
  expect(saves).toEqual([]);
});

test("the public preset waits for the system dialog", async ({ page }) => {
  const saves = recordSaves(page);
  await gotoApp(page, "default");
  await openSettings(page);
  await preset(page, PUBLIC).getByRole("button", { name: `Use ${PUBLIC}`, exact: true }).click();
  const dialog = page.getByRole("alertdialog", { name: "Use this network?" });
  await expect(dialog).toContainText(PUBLIC_NOTICE);
  await expect(dialog).toContainText("https://ethereum-sepolia-rpc.publicnode.com");
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(preset(page, PUBLIC).getByRole("status")).toContainText("Nothing was saved.");
  await expect(page.locator("#settings-network .row").filter({ hasText: "Public Sepolia endpoint" })).toHaveCount(0);

  await preset(page, PUBLIC).getByRole("button", { name: `Use ${PUBLIC}`, exact: true }).click();
  await page.getByRole("alertdialog", { name: "Use this network?" }).getByRole("button", { name: "Use network", exact: true }).click();
  const saved = page.locator("#settings-network .row").filter({ hasText: "Public Sepolia endpoint" });
  await expect(saved).toContainText("Active");
  await expect(saved).toContainText("https://ethereum-sepolia-rpc.publicnode.com");
  expect(saves).toEqual(["sepolia-public", "sepolia-public"]);
});

// Go sends the local test network as off and stopped. Until its service is part of the app, Use
// fails, and the row then says what is needed in Go's words.
test("the local test network row shows Go's state and says what it needs", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  const local = preset(page, LOCAL);
  await expect(local).toContainText("The local test network is off.");
  await expect(local).not.toContainText("Needs setup");
  await local.getByRole("button", { name: `Use ${LOCAL}`, exact: true }).click();
  const alert = local.getByRole("alert");
  await expect(alert).toContainText("The local test network is not ready.");
  await expect(alert).toContainText("The local test network is not available in this copy of Access Layer yet. Choose another network for now.");
  await expect(alert).not.toContainText("Its row under Network");
  await expect(page.locator("#settings-network").getByText("No network is active.")).toBeVisible();
});

test("your own provider uses the secure prompt on Sepolia", async ({ page }) => {
  const tests: string[] = [];
  page.on("console", (msg) => {
    const m = /rpc test chain=(\d+)/.exec(msg.text());
    if (m) {
      tests.push(m[1] ?? "");
    }
  });
  await gotoApp(page, "default");
  await openSettings(page);
  const own = preset(page, OWN);
  await own.getByRole("button", { name: `Use ${OWN}`, exact: true }).click();
  // Any supported network can be picked; Sepolia is the default.
  await expect(own.getByRole("combobox", { name: "Network to use" })).toHaveValue("11155111");
  await own.getByRole("button", { name: "Enter address", exact: true }).click();
  const prompt = page.getByRole("alertdialog", { name: "Enter Ethereum RPC URL" });
  await prompt.getByRole("button", { name: "Capture", exact: true }).click();
  await expect(own).toContainText("https://ethereum-sepolia.example.org");
  // The address is tested as soon as it is entered, with no click.
  await expect.poll(() => tests).toEqual(["11155111"]);
  // Picking another network tests the same address again on it.
  await own.getByRole("combobox", { name: "Network to use" }).selectOption("84532");
  await expect.poll(() => tests).toEqual(["11155111", "84532"]);
});

test("a custom network is added next to the saved networks", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await expect(page.locator("#settings-advanced").getByRole("button", { name: "Add network", exact: true })).toHaveCount(0);
  await page.locator("#settings-network").getByRole("button", { name: "Add network", exact: true }).click();
  await expect(page.locator("#settings-network").getByText("New network")).toBeVisible();
});
