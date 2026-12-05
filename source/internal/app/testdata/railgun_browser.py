"""Opens a wallet bridge URL in headless Chromium for railgun_browser_test.go.

The page runs the bundled Railgun engine against the test's fake upstreams. Console
output goes to stdout so the Go test log shows what the engine did.
"""
import sys
from playwright.sync_api import sync_playwright

url, seconds = sys.argv[1], int(sys.argv[2])
wallet = sys.argv[3] if len(sys.argv) > 3 else ""
# "engine" keeps the background engine page (DA-54) open, as the app's hidden web view
# does, until the test kills this process.
engine = wallet == "engine"
if engine:
    wallet = ""

# A scripted EIP-6963 wallet: it answers account and chain queries and records what it
# is asked to send, returning fixed identifiers.
FAKE_WALLET = """
(() => {
  const addr = "%s";
  const provider = { request: async ({ method, params }) => {
    if (method === "eth_accounts" || method === "eth_requestAccounts") return [addr];
    if (method === "eth_chainId") return "0xaa36a7";
    if (method === "wallet_sendCalls") { console.log("wallet_sendCalls " + JSON.stringify(params)); return { id: "batch-test-1" }; }
    if (method === "eth_sendTransaction") { console.log("eth_sendTransaction " + JSON.stringify(params)); return "0x" + "ab".repeat(32); }
    if (method === "wallet_getCallsStatus") return { version: "2.0.0", id: params[0], chainId: "0xaa36a7", atomic: true, status: 200, receipts: [{ status: "0x1", transactionHash: "0x" + "cd".repeat(32) }] };
    throw Object.assign(new Error("unsupported " + method), { code: 4200 });
  } };
  const announce = () => window.dispatchEvent(new CustomEvent("eip6963:announceProvider", { detail: { info: { uuid: "test", name: "Test Wallet", rdns: "test.wallet" }, provider } }));
  window.addEventListener("eip6963:requestProvider", announce);
})();
"""
with sync_playwright() as p:
    browser = p.chromium.launch()
    page = browser.new_page()
    if wallet:
        page.add_init_script(FAKE_WALLET % wallet)
    page.on("console", lambda m: print("console:", m.type, m.text[:300], flush=True))
    page.on("response", lambda r: r.status >= 400 and print("http:", r.status, r.url.split("?")[0][-90:], flush=True))
    page.on("pageerror", lambda e: print("pageerror:", str(e)[:300], flush=True))
    page.goto(url)
    if engine:
        page.wait_for_timeout(seconds * 1000)
        browser.close()
        sys.exit(0)
    deadline = seconds * 1000
    waited = 0
    last = ""
    while waited < deadline:
        page.wait_for_timeout(250)
        waited += 250
        status = page.evaluate("document.getElementById('status-text')?.textContent || ''")
        detail = page.evaluate("document.getElementById('detail-text')?.textContent || ''")
        if status + detail != last:
            last = status + detail
            print("status:", status, "|", detail, flush=True)
        if "You can close this tab" in detail or "failed" in status.lower() or "declined" in status.lower():
            print("final:", status, "|", detail, flush=True)
            break
    browser.close()
