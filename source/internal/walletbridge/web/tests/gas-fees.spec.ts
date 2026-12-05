import { expect, test } from "@playwright/test";
import { readFileSync } from "node:fs";

const origin = "http://127.0.0.1:42871";
const sender = "0x52908400098527886E0F7030069857D2E4169EE7";
const recipient = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC";

for (const tip of ["0x1dcd6500", "0x3b9aca00", "0x77359400", "0x0", "0xb2d05e01", "invalid"]) {
  test(`transaction fee suggestion ${tip} is validated before wallet approval`, async ({ page }) => {
    const invalid = tip === "invalid" || tip === "0xb2d05e01";
    // Intercept every bridge request so an installed app's fixed port remains untouched.
    await page.route(`${origin}/**`, async (route) => {
      const path = new URL(route.request().url()).pathname;
      if (path === "/session") {
        await route.fulfill({ json: { operationId: "gas-operation", kind: "sign_tx", targetChainId: 11155111, matchingCode: "1234", sessionToken: "test-session", signTx: { from: sender, to: recipient, valueHex: "0x7", dataHex: "0x", maxFeePerGasHex: "0xb2d05e00", maxPriorityFeePerGasHex: tip, summary: { kind: "eth", asset: "ETH", recipient, amount: "7", decimals: 18 } } } });
      } else if (path === "/result") {
        await route.fulfill({ json: { ok: true } });
      } else if (["/", "/app.js", "/app.css"].includes(path)) {
        const file = path === "/" ? "index.html" : path.slice(1);
        await route.fulfill({ body: readFileSync(`embedded/${file}`), contentType: file.endsWith(".js") ? "text/javascript" : file.endsWith(".css") ? "text/css" : "text/html" });
      } else {
        throw new Error(`Unexpected bridge request ${path}`);
      }
    });
    await page.addInitScript(({ sender }) => {
      const calls: { method: string; params?: unknown[] }[] = [];
      (window as unknown as { __feeCalls: unknown }).__feeCalls = calls;
      window.addEventListener("eip6963:requestProvider", () => window.dispatchEvent(new CustomEvent("eip6963:announceProvider", { detail: { info: { uuid: "test-wallet", name: "Test wallet", rdns: "test.wallet" }, provider: { request: async (req: { method: string; params?: unknown[] }) => {
        calls.push(req);
        if (req.method === "eth_accounts") return [sender];
        if (req.method === "eth_chainId") return "0xaa36a7";
        if (req.method === "eth_sendTransaction") return "0x" + "ab".repeat(32);
        throw new Error(`Unexpected wallet method ${req.method}`);
      } } } })));
    }, { sender });
    await page.goto(`${origin}/#${"a".repeat(64)}`);
    await expect(page.locator("#status-text")).toHaveText(invalid ? "Invalid signing session payload." : "Transaction submitted.");
    const sent = await page.evaluate(() => (window as unknown as { __feeCalls: { method: string; params?: unknown[] }[] }).__feeCalls.filter((c) => c.method === "eth_sendTransaction"));
    if (invalid) expect(sent).toEqual([]);
    else expect(sent[0]?.params?.[0]).toMatchObject({ from: sender, to: recipient, value: "0x7", maxFeePerGas: "0xb2d05e00", maxPriorityFeePerGas: tip });
  });
}
