import { test, expect, type Page } from "@playwright/test";
import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import readline from "node:readline";
import http from "node:http";
import { prepareSignCall, type CallView, type SessionSignCall, type TokenView } from "../src/defi";
import type { SessionSendCalls } from "../src/pairs";
import { verifyMorpho, verifyMorphoBatch, type MorphoCall } from "../src/morpho";

const BRIDGE_ORIGIN = "http://127.0.0.1:42871";
const EXPECTED_CSP =
  "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'";

const ALLOWED_RPC_METHODS = new Set([
  "eth_requestAccounts",
  "eth_accounts",
  "eth_chainId",
  "wallet_switchEthereumChain",
]);

const ALLOWED_TYPED_RPC_METHODS = new Set([
  "eth_requestAccounts",
  "eth_accounts",
  "eth_chainId",
  "wallet_switchEthereumChain",
  "eth_sendTransaction",
  "wallet_getCapabilities",
  "wallet_sendCalls",
  "wallet_getCallsStatus",
  "wallet_requestExecutionPermissions",
]);

// Fixed test chain profile and deterministic test addresses.
const SEPOLIA_CHAIN_ID = 11155111;
const SEPOLIA_CHAIN_HEX = "0xaa36a7";
const ANVIL_CHAIN_ID = 31337;
const ANVIL_CHAIN_HEX = "0x7a69";

const ADDR_PRIMARY_LOWER = "0x52908400098527886e0f7030069857d2e4169ee7";
const ADDR_PRIMARY_CHECKSUM = "0x52908400098527886E0F7030069857D2E4169EE7";
const ADDR_SECOND_LOWER = "0x8617e340b3d01fa5f11f306f4090fd50e238070d";
const ADDR_SECOND_CHECKSUM = "0x8617E340B3D01FA5F11F306F4090FD50E238070D";

interface HarnessResultEntry {
  operationId: string;
  kind: string;
  status: string;
  address?: string;
  chainId?: number;
  targetChainId?: number;
  providerName?: string;
  errorCode?: string;
  txHash?: string;
  batchCallId?: string;
  rawGrantJson?: string;
}

interface HarnessWalletState {
  connected: boolean;
  address?: string;
  chainId?: number;
}

interface HarnessResponse {
  ok: boolean;
  error?: string;
  url?: string;
  operationId?: string;
  matchingCode?: string;
  activeOperation?: { operationId: string } | null;
  walletState?: HarnessWalletState;
  results?: HarnessResultEntry[];
  vectors?: DefiVector[];
  morphoVectors?: MorphoVector[];
}

interface MorphoVector {
  name: string;
  calls: MorphoCall[];
  go: boolean;
}

interface DefiVector {
  name: string;
  to: string;
  valueHex: string;
  dataHex: string;
  roles: Record<string, string>;
  tokens: Record<string, number>;
  go: "ok" | "malformed" | "foreign_proceeds" | "unlabeled";
  view?: CallView;
}

class BridgeHarnessClient {
  private proc: ChildProcessWithoutNullStreams;
  private lines: readline.Interface;
  private queue: Array<(line: string) => void> = [];
  private buffer: string[] = [];

  constructor(binPath: string) {
    this.proc = spawn(binPath, ["-test.run=^TestPlaywrightBridgeHarness$"], {
      env: {
        ...process.env,
        AL_WALLETBRIDGE_PLAYWRIGHT_HARNESS: "1",
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    this.lines = readline.createInterface({ input: this.proc.stdout });
    this.lines.on("line", (line) => {
      // Skip go test banner lines if any, process only JSON lines.
      if (!line.startsWith("{")) {
        return;
      }
      const next = this.queue.shift();
      if (next) {
        next(line);
      } else {
        this.buffer.push(line);
      }
    });
  }

  private nextLine(): Promise<string> {
    const existing = this.buffer.shift();
    if (existing !== undefined) {
      return Promise.resolve(existing);
    }
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        reject(new Error("Timed out waiting for bridge harness response"));
      }, 10_000);
      this.queue.push((line) => {
        clearTimeout(timer);
        resolve(line);
      });
    });
  }

  async waitReady(): Promise<void> {
    const raw = await this.nextLine();
    const parsed = JSON.parse(raw) as HarnessResponse;
    if (!parsed.ok) {
      throw new Error(`Harness failed to start: ${parsed.error ?? "unknown"}`);
    }
  }

  async send(cmd: Record<string, unknown>): Promise<HarnessResponse> {
    this.proc.stdin.write(JSON.stringify(cmd) + "\n");
    const raw = await this.nextLine();
    return JSON.parse(raw) as HarnessResponse;
  }

  async close(): Promise<void> {
    try {
      await this.send({ cmd: "quit" });
    } catch {
      // Ignore shutdown races.
    }
    this.lines.close();
    this.proc.kill();
  }
}

interface MockProviderConfig {
  uuid: string;
  name: string;
  rdns: string;
  icon?: string;
  accounts: string[];
  postSwitchAccounts?: string[];
  chainIdHex: string;
  switchBehavior?: "ok" | "reject_4001" | "unrecognized_4902" | "wrapped_4902" | "no_switch";
  connectBehavior?: "ok" | "reject_4001_with_cause";
  sendTxHash?: string;
  sendTxReject?: boolean;
  sendTxError?: { code: number; message: string };
  minMaxFeePerGas?: string;
  // The wallet moves to this chain right after it answers eth_chainId.
  chainAfterGuard?: string;
  atomicStatus?: "supported" | "ready" | "unsupported";
  batchCallId?: string;
  batchTxHash?: string;
  // How wallet_getCallsStatus answers after wallet_sendCalls: by default pending once,
  // then confirmed.
  batchStatus?: "reject_4001" | "pending";
  grantResponse?: unknown;
  grantError?: { code?: number; message?: string };
}

interface RecordedRPCCall {
  provider: string;
  method: string;
  params?: unknown[];
}

async function installMockEIP6963Providers(
  page: Page,
  providers: MockProviderConfig[]
): Promise<void> {
  await page.addInitScript((configs: MockProviderConfig[]) => {
    const calls: RecordedRPCCall[] = [];
    (window as unknown as Record<string, unknown>).__rpcCalls = calls;

    const stateMap = new Map<string, { chainIdHex: string; switched: boolean }>();
    for (const cfg of configs) {
      stateMap.set(cfg.uuid, { chainIdHex: cfg.chainIdHex, switched: false });
    }

    window.addEventListener("eip6963:requestProvider", () => {
      for (const cfg of configs) {
        const provider = {
          request: async (args: { method: string; params?: unknown[] }) => {
            calls.push({
              provider: cfg.uuid,
              method: args.method,
              params: args.params,
            });
            const st = stateMap.get(cfg.uuid)!;
            switch (args.method) {
              case "eth_requestAccounts":
                if (cfg.connectBehavior === "reject_4001_with_cause") {
                  throw { code: 4001, message: "User rejected the request.", cause: { code: -32000 } };
                }
                return cfg.accounts;
              case "eth_accounts":
                return st.switched && cfg.postSwitchAccounts
                  ? cfg.postSwitchAccounts
                  : cfg.accounts;
              case "eth_chainId": {
                const answer = st.chainIdHex;
                if (cfg.chainAfterGuard) {
                  st.chainIdHex = cfg.chainAfterGuard;
                }
                return answer;
              }
              case "wallet_switchEthereumChain": {
                if (cfg.switchBehavior === "reject_4001") {
                  throw { code: 4001, message: "User rejected the request." };
                }
                if (cfg.switchBehavior === "unrecognized_4902") {
                  throw { code: 4902, message: "Unrecognized chain ID" };
                }
                if (cfg.switchBehavior === "wrapped_4902") {
                  throw {
                    code: -32603,
                    data: { originalError: { code: 4902 } },
                  };
                }
                if (cfg.switchBehavior === "no_switch") {
                  return null;
                }
                const target = (args.params?.[0] as { chainId?: string } | undefined)?.chainId;
                if (target) {
                  st.chainIdHex = target;
                  st.switched = true;
                }
                return null;
              }
              case "eth_sendTransaction": {
                if (cfg.sendTxReject) {
                  throw { code: 4001, message: "User rejected transaction" };
                }
                if (cfg.sendTxError) {
                  throw cfg.sendTxError;
                }
                if (cfg.minMaxFeePerGas) {
                  const fee = (args.params?.[0] as { maxFeePerGas?: string } | undefined)?.maxFeePerGas;
                  if (!fee || BigInt(fee) < BigInt(cfg.minMaxFeePerGas)) {
                    throw { code: -32000, message: "max fee per gas less than block base fee" };
                  }
                }
                // Modelled on MetaMask's validateParamChainId (transaction-controller).
                const txChain = (args.params?.[0] as { chainId?: string } | undefined)?.chainId;
                if (txChain && txChain.toLowerCase() !== st.chainIdHex.toLowerCase()) {
                  throw { code: -32602, message: "Invalid transaction params: chainId must match the network client" };
                }
                return cfg.sendTxHash ?? "0x" + "aa".repeat(32);
              }
              case "wallet_getCapabilities": {
                const status = cfg.atomicStatus ?? "unsupported";
                return { [st.chainIdHex]: { atomic: { status } } };
              }
              case "wallet_sendCalls": {
                return { id: cfg.batchCallId ?? "0xbatchcall01" };
              }
              case "wallet_getCallsStatus": {
                if (cfg.batchStatus === "reject_4001") {
                  throw { code: 4001, message: "User rejected the request." };
                }
                if (cfg.batchStatus === "pending") {
                  return { status: 100 };
                }
                const polls = calls.filter((c) => c.method === "wallet_getCallsStatus").length;
                if (polls === 1) {
                  return { status: 100 };
                }
                return {
                  status: 200,
                  receipts: [{ transactionHash: cfg.batchTxHash ?? "0x" + "bb".repeat(32) }],
                };
              }
              case "wallet_requestExecutionPermissions": {
                if (cfg.grantError) throw cfg.grantError;
                return cfg.grantResponse ?? [{ context: "0xdeadbeef", signerMeta: { delegationManager: "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3" } }];
              }
              default:
                throw { code: -32601, message: `Unexpected method ${args.method}` };
            }
          },
        };

        window.dispatchEvent(
          new CustomEvent("eip6963:announceProvider", {
            detail: Object.freeze({
              info: Object.freeze({
                uuid: cfg.uuid,
                name: cfg.name,
                rdns: cfg.rdns,
                icon: cfg.icon ?? "data:image/svg+xml,<svg onload=window.__xss=1></svg>",
              }),
              provider,
            }),
          })
        );
      }
    });
  }, providers);
}

async function assertOnlyAllowedRPCMethods(page: Page): Promise<RecordedRPCCall[]> {
  const calls = (await page.evaluate(
    () => (window as unknown as Record<string, unknown>).__rpcCalls as RecordedRPCCall[] | undefined
  )) ?? [];
  for (const call of calls) {
    expect(
      ALLOWED_RPC_METHODS.has(call.method),
      `Forbidden RPC method called: ${call.method}`
    ).toBe(true);
  }
  return calls;
}

function rawHttpRequest(opts: {
  method: string;
  path: string;
  headers?: Record<string, string>;
  body?: string;
}): Promise<{ status: number; headers: http.IncomingHttpHeaders; body: string }> {
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        host: "127.0.0.1",
        port: 42871,
        method: opts.method,
        path: opts.path,
        headers: opts.headers,
      },
      (res) => {
        let data = "";
        res.setEncoding("utf8");
        res.on("data", (chunk) => (data += chunk));
        res.on("end", () =>
          resolve({
            status: res.statusCode ?? 0,
            headers: res.headers,
            body: data,
          })
        );
      }
    );
    req.on("error", reject);
    if (opts.body !== undefined) {
      req.write(opts.body);
    }
    req.end();
  });
}

function assertSecurityHeadersMap(headers: http.IncomingHttpHeaders): void {
  expect(headers["content-security-policy"]).toBe(EXPECTED_CSP);
  expect(headers["x-frame-options"]).toBe("DENY");
  expect(headers["x-content-type-options"]).toBe("nosniff");
  expect(headers["cache-control"]).toBe("no-store");
  expect(headers["referrer-policy"]).toBe("no-referrer");
  expect(headers["set-cookie"]).toBeUndefined();
  for (const key of Object.keys(headers)) {
    expect(key.toLowerCase().startsWith("access-control-")).toBe(false);
  }
}

let harness: BridgeHarnessClient;

test.beforeAll(async () => {
  const binPath = process.env.AL_WALLETBRIDGE_HARNESS_BIN;
  if (!binPath) {
    throw new Error("AL_WALLETBRIDGE_HARNESS_BIN must point to the compiled walletbridge harness binary");
  }
  harness = new BridgeHarnessClient(binPath);
  await harness.waitReady();
});

test.afterAll(async () => {
  if (harness) {
    await harness.close();
  }
});

test.beforeEach(async () => {
  const res = await harness.send({ cmd: "reset" });
  expect(res.ok).toBe(true);
});

test("wallet requests display the onboarding background without intercepting the picker", async ({ page }) => {
  const violations: string[] = [];
  await page.addInitScript(() => {
    (window as unknown as { __backgroundCSP: string[] }).__backgroundCSP = [];
    document.addEventListener("securitypolicyviolation", (event) => {
      (window as unknown as { __backgroundCSP: string[] }).__backgroundCSP.push(event.violatedDirective);
    });
  });
  page.on("request", (request) => {
    if (!request.url().startsWith(BRIDGE_ORIGIN)) violations.push(request.url());
  });
  await installMockEIP6963Providers(page, [
    { uuid: "wallet-1", name: "Alpha Wallet", rdns: "io.alpha.wallet", accounts: [ADDR_PRIMARY_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX },
    { uuid: "wallet-2", name: "Beta Wallet", rdns: "io.beta.wallet", accounts: [ADDR_SECOND_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX },
  ]);
  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);
  await expect(page.locator("#wallet-background-lines>g:last-child path")).toHaveCount(6);
  await expect.poll(() => page.locator("#wallet-background-glow").evaluate((node: HTMLCanvasElement) =>
    node.getContext("2d")!.getImageData(0, 0, node.width, node.height).data.some((value, index) => index % 4 === 3 && value > 0)
  )).toBe(true);
  await page.screenshot({ path: "/private/tmp/verity-wallet-onboarding-background.png" });
  await page.setViewportSize({ width: 1000, height: 700 });
  await expect(page.locator("#wallet-background-lines")).toHaveAttribute("viewBox", "0 0 1000 700");
  await page.getByRole("button", { name: /Alpha Wallet/ }).click();
  await expect(page.locator("#status-text")).toHaveText("Wallet connected.");
  expect(violations).toEqual([]);
  expect(await page.evaluate(() => (window as unknown as { __backgroundCSP: string[] }).__backgroundCSP)).toEqual([]);
});

for (const mode of ["reduced motion", "unavailable canvas"] as const) {
  test(`wallet connection still works with ${mode}`, async ({ page }) => {
    if (mode === "reduced motion") await page.emulateMedia({ reducedMotion: "reduce" });
    else await page.addInitScript(() => { HTMLCanvasElement.prototype.getContext = () => null; });
    await installMockEIP6963Providers(page, [
      { uuid: "wallet-1", name: "Alpha Wallet", rdns: "io.alpha.wallet", accounts: [ADDR_PRIMARY_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX },
    ]);
    const op = await harness.send({ cmd: "start_connect" });
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Wallet connected.");
    if (mode === "reduced motion") {
      await expect(page.locator("#wallet-background-lines>g:last-child path")).toHaveCount(6);
      expect(await page.locator("#wallet-background-glow").evaluate((node: HTMLCanvasElement) =>
        node.getContext("2d")!.getImageData(0, 0, node.width, node.height).data.every((value) => value === 0)
      )).toBe(true);
    }
  });
}

test("1. Multi-provider EIP-6963 picker, fragment clearing, matching code, and allow-listed RPCs", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "wallet-1",
      name: "Alpha Wallet",
      rdns: "io.alpha.wallet",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
    {
      uuid: "wallet-2",
      name: "Beta Wallet",
      rdns: "io.beta.wallet",
      accounts: [ADDR_SECOND_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);

  const op = await harness.send({ cmd: "start_connect" });
  expect(op.ok).toBe(true);
  expect(op.url).toMatch(/^http:\/\/127\.0\.0\.1:42871\/#[0-9a-f]{64}$/);

  await page.goto(op.url!);

  // Fragment must be cleared immediately via history.replaceState.
  await expect
    .poll(async () => page.evaluate(() => ({ hash: location.hash, href: location.href })))
    .toEqual({ hash: "", href: `${BRIDGE_ORIGIN}/` });

  // Matching code must match Go operation metadata.
  await expect(page.locator("#matching-code")).toHaveText(op.matchingCode!);

  // Both providers displayed as text-only buttons.
  const buttons = page.locator("#provider-list button");
  await expect(buttons).toHaveCount(2);
  await expect(buttons.nth(0)).toContainText("Alpha Wallet");
  await expect(buttons.nth(1)).toContainText("Beta Wallet");

  // Select the second provider.
  await buttons.nth(1).click();
  await expect(page.locator("#status-text")).toHaveText("Wallet connected.");

  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => `${c.provider}:${c.method}`)).toEqual([
    "wallet-2:eth_requestAccounts",
    "wallet-2:eth_chainId",
  ]);

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState).toEqual({
    connected: true,
    address: ADDR_SECOND_CHECKSUM,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(st.activeOperation).toBeUndefined();
});

test("2. Hostile HTML/XSS in EIP-6963 provider name, rdns, and icon renders strictly as text", async ({
  page,
}) => {
  const hostileName = `<img src=x onerror="window.__xss=1"><b>Evil</b>`;
  const hostileRdns = `<script>window.__xss=2</script>evil.rdns`;

  await installMockEIP6963Providers(page, [
    {
      uuid: "hostile-1",
      name: hostileName,
      rdns: hostileRdns,
      icon: "data:image/svg+xml,<svg onload=window.__xss=3></svg>",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
    {
      uuid: "benign-2",
      name: "Safe Wallet",
      rdns: "io.safe.wallet",
      accounts: [ADDR_SECOND_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);

  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);

  await expect(page.locator("#provider-list button")).toHaveCount(2);
  await expect(page.locator("#provider-list button").nth(0)).toContainText(hostileName);
  await expect(page.locator("#provider-list button").nth(0)).toContainText(hostileRdns);

  // Only the trusted background SVG and external script may appear.
  const domAudit = await page.evaluate(() => ({
    xss: (window as unknown as Record<string, unknown>).__xss ?? null,
    imgs: document.querySelectorAll("img").length,
    svgs: document.querySelectorAll("svg").length,
    bolds: document.querySelectorAll("b").length,
    scripts: document.querySelectorAll("script").length,
  }));
  expect(domAudit).toEqual({
    xss: null,
    imgs: 0,
    svgs: 1,
    bolds: 0,
    scripts: 1, // only /app.js
  });

  await assertOnlyAllowedRPCMethods(page);
});

test("3. Zero-provider state reports no_provider and leaves wallet_state untouched", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, []);

  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);

  await expect(page.locator("#status-text")).toHaveText(
    "No EIP-6963 browser wallet detected."
  );

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.results?.[0]?.status).toBe("no_provider");
  await assertOnlyAllowedRPCMethods(page);
});

test("4. GET /, /app.js, /app.css carry zero secrets and enforce Host/Origin/CSP/framing/no-CORS/no-cookies", async ({
  page,
}) => {
  const op = await harness.send({ cmd: "start_connect" });
  const bootstrapToken = op.url!.split("#")[1]!;

  for (const path of ["/", "/app.js", "/app.css"]) {
    const resp = await rawHttpRequest({
      method: "GET",
      path,
      headers: { Host: "127.0.0.1:42871" },
    });
    expect(resp.status).toBe(200);
    assertSecurityHeadersMap(resp.headers);
    expect(resp.body).not.toContain(bootstrapToken);
    expect(resp.body).not.toContain(op.operationId!);
    expect(resp.body).not.toContain(op.matchingCode!);
  }

  // Bad Host -> 403.
  const badHost = await rawHttpRequest({
    method: "GET",
    path: "/",
    headers: { Host: "evil.example:42871" },
  });
  expect(badHost.status).toBe(403);
  assertSecurityHeadersMap(badHost.headers);

  // Bad Origin on POST /session -> 403.
  const badOrigin = await rawHttpRequest({
    method: "POST",
    path: "/session",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: "https://evil.example",
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ token: bootstrapToken }),
  });
  expect(badOrigin.status).toBe(403);
  assertSecurityHeadersMap(badOrigin.headers);

  // Wrong Content-Type -> 415.
  const badCT = await rawHttpRequest({
    method: "POST",
    path: "/session",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "text/plain",
    },
    body: JSON.stringify({ token: bootstrapToken }),
  });
  expect(badCT.status).toBe(415);
  assertSecurityHeadersMap(badCT.headers);

});

test("4b. The browser refuses to render the bridge inside a frame", async ({ page }) => {
  // X-Frame-Options: DENY and frame-ancestors 'none'. Playwright evaluates inside
  // cross-origin frames, so this reads what the frame actually rendered.
  const bridgeResponse = page.waitForResponse((r) => r.url() === `${BRIDGE_ORIGIN}/`);
  await page.setContent(`<iframe id="f" src="${BRIDGE_ORIGIN}/"></iframe>`);
  expect((await bridgeResponse).status()).toBe(200);
  await page.waitForTimeout(300);
  const child = page.frames().find((f) => f !== page.mainFrame());
  expect(child, "iframe frame must exist").toBeTruthy();
  // A blocked frame is an error page; a rendered one is the bridge page with its #status-text.
  const rendered = await child!.evaluate(() => document.getElementById("status-text") !== null);
  expect(rendered).toBe(false);
});

test("5. Bootstrap replay, session replay, expiry, and invalid schema/unknown fields are rejected", async () => {
  // Bootstrap & session replay.
  const op1 = await harness.send({ cmd: "start_connect" });
  const boot1 = op1.url!.split("#")[1]!;

  const sess1 = await rawHttpRequest({
    method: "POST",
    path: "/session",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ token: boot1 }),
  });
  expect(sess1.status).toBe(200);
  const sessionToken = (JSON.parse(sess1.body) as { sessionToken: string }).sessionToken;

  // Replay bootstrap token -> 401.
  const replayBoot = await rawHttpRequest({
    method: "POST",
    path: "/session",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ token: boot1 }),
  });
  expect(replayBoot.status).toBe(401);

  // Invalid schema (unknown field) -> 400 and wallet_state untouched.
  const badSchema = await rawHttpRequest({
    method: "POST",
    path: "/result",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
      "X-Bridge-Session": sessionToken,
    },
    body: JSON.stringify({
      operationId: op1.operationId,
      status: "ok",
      address: ADDR_PRIMARY_CHECKSUM,
      chainIdHex: SEPOLIA_CHAIN_HEX,
      unknownField: true,
    }),
  });
  expect(badSchema.status).toBe(400);

  // Valid result -> 200.
  const goodRes = await rawHttpRequest({
    method: "POST",
    path: "/result",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
      "X-Bridge-Session": sessionToken,
    },
    body: JSON.stringify({
      operationId: op1.operationId,
      status: "ok",
      address: ADDR_PRIMARY_CHECKSUM,
      chainIdHex: SEPOLIA_CHAIN_HEX,
    }),
  });
  expect(goodRes.status).toBe(200);

  // Replay session token -> 401.
  const replayRes = await rawHttpRequest({
    method: "POST",
    path: "/result",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
      "X-Bridge-Session": sessionToken,
    },
    body: JSON.stringify({
      operationId: op1.operationId,
      status: "ok",
      address: ADDR_SECOND_CHECKSUM,
      chainIdHex: SEPOLIA_CHAIN_HEX,
    }),
  });
  expect(replayRes.status).toBe(401);

  // Expiry rejected.
  const op2 = await harness.send({ cmd: "start_connect" });
  const boot2 = op2.url!.split("#")[1]!;
  await harness.send({ cmd: "advance_ms", ms: 6 * 60 * 1000 });
  const expiredResp = await rawHttpRequest({
    method: "POST",
    path: "/session",
    headers: {
      Host: "127.0.0.1:42871",
      Origin: BRIDGE_ORIGIN,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ token: boot2 }),
  });
  expect(expiredResp.status).toBe(401);

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.address).toBe(ADDR_PRIMARY_CHECKSUM);
  expect(st.results?.length).toBe(1);
});

test("6. Canceled and competing operations cannot mutate wallet_state", async ({
  context,
}) => {
  // Part A: Cancel before provider selection invalidates stale tab.
  const page1 = await context.newPage();
  await installMockEIP6963Providers(page1, [
    {
      uuid: "w1",
      name: "Wallet One",
      rdns: "io.one",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
    {
      uuid: "w2",
      name: "Wallet Two",
      rdns: "io.two",
      accounts: [ADDR_SECOND_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);

  const op1 = await harness.send({ cmd: "start_connect" });
  await page1.goto(op1.url!);
  await expect(page1.locator("#provider-list button")).toHaveCount(2);

  // Cancel in Go while browser tab is sitting at the picker.
  await harness.send({ cmd: "cancel" });

  // Stale tab clicks Wallet One -> bridge rejects /result with 401 and leaves wallet_state empty.
  await page1.locator("#provider-list button").nth(0).click();
  await expect(page1.locator("#status-text")).toHaveText(
    "Operation is no longer active in Access Layer."
  );
  let st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  await assertOnlyAllowedRPCMethods(page1);
  await page1.close();

  // Part B: Competing superseding operation invalidates tab A while tab B succeeds.
  const tabA = await context.newPage();
  await installMockEIP6963Providers(tabA, [
    {
      uuid: "wA1",
      name: "Stale Wallet A",
      rdns: "io.stale.a",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
    {
      uuid: "wA2",
      name: "Stale Wallet B",
      rdns: "io.stale.b",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);
  const opA = await harness.send({ cmd: "start_connect" });
  await tabA.goto(opA.url!);
  await expect(tabA.locator("#provider-list button")).toHaveCount(2);

  // Start newer competing connect operation B -> invalidates A immediately.
  const tabB = await context.newPage();
  await installMockEIP6963Providers(tabB, [
    {
      uuid: "wB",
      name: "Fresh Wallet",
      rdns: "io.fresh",
      accounts: [ADDR_SECOND_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);
  const opB = await harness.send({ cmd: "start_connect" });
  await tabB.goto(opB.url!);
  await expect(tabB.locator("#status-text")).toHaveText("Wallet connected.");

  // Now stale tabA attempts to finish -> rejected, cannot overwrite ADDR_SECOND_CHECKSUM!
  await tabA.locator("#provider-list button").nth(0).click();
  await expect(tabA.locator("#status-text")).toHaveText(
    "Operation is no longer active in Access Layer."
  );

  st = await harness.send({ cmd: "state" });
  expect(st.walletState).toEqual({
    connected: true,
    address: ADDR_SECOND_CHECKSUM,
    chainId: SEPOLIA_CHAIN_ID,
  });
  await assertOnlyAllowedRPCMethods(tabA);
  await assertOnlyAllowedRPCMethods(tabB);
  await tabA.close();
  await tabB.close();
});

test("7. Switch network uses eth_accounts post-switch recheck (never eth_requestAccounts)", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      postSwitchAccounts: [ADDR_SECOND_LOWER],
      chainIdHex: "0x1", // starts on wrong chain (Mainnet)
      switchBehavior: "ok",
    },
  ]);

  const op = await harness.send({ cmd: "start_switch", chainId: SEPOLIA_CHAIN_ID });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);

  await expect(page.locator("#status-text")).toHaveText("Switched to Sepolia.");

  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "wallet_switchEthereumChain",
    "eth_chainId",
    "eth_accounts",
  ]);
  expect(calls[0]?.params).toEqual([{ chainId: SEPOLIA_CHAIN_HEX }]);
  expect(calls.some((c) => c.method === "eth_requestAccounts")).toBe(false);

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState).toEqual({
    connected: true,
    address: ADDR_SECOND_CHECKSUM,
    chainId: SEPOLIA_CHAIN_ID,
  });
});

test("8. Rejected switch (4001) leaves wallet_state unchanged and reports rejected", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: "0x1",
      switchBehavior: "reject_4001",
    },
  ]);

  const op = await harness.send({ cmd: "start_switch", chainId: SEPOLIA_CHAIN_ID });
  await page.goto(op.url!);

  await expect(page.locator("#status-text")).toHaveText(
    "Network switch rejected in wallet."
  );

  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["wallet_switchEthereumChain"]);

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.results?.[0]?.status).toBe("rejected");
  expect(st.results?.[0]?.errorCode).toBe("4001");
});

test("9. EIP-3326 4902 unrecognized_chain (including wrapped -32603) shows manual-add guidance with zero wallet_addEthereumChain", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      switchBehavior: "wrapped_4902",
    },
  ]);

  const op = await harness.send({ cmd: "start_switch", chainId: ANVIL_CHAIN_ID });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);

  await expect(page.locator("#status-text")).toHaveText(
    "Anvil is not configured in MockMask."
  );
  const guidance = await page.locator("#guidance-box").textContent();
  expect(guidance).toContain("31337");
  expect(guidance).toContain(ANVIL_CHAIN_HEX);
  expect(guidance).toContain("same loopback node");

  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["wallet_switchEthereumChain"]);
  expect(calls.some((c) => c.method === "wallet_addEthereumChain")).toBe(false);

  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.results?.[0]?.status).toBe("unrecognized_chain");
  expect(st.results?.[0]?.errorCode).toBe("4902");
});

test("10. Plain top-level 4902 maps to unrecognized_chain with manual-add guidance", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      switchBehavior: "unrecognized_4902",
    },
  ]);
  const op = await harness.send({ cmd: "start_switch", chainId: ANVIL_CHAIN_ID });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Anvil is not configured in MockMask.");
  await expect(page.locator("#guidance-box")).toContainText("31337");
  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["wallet_switchEthereumChain"]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("unrecognized_chain");
});

test("11. A wallet that ignores the switch reports chain_mismatch and keeps wallet_state", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      switchBehavior: "no_switch",
    },
  ]);
  const op = await harness.send({ cmd: "start_switch", chainId: ANVIL_CHAIN_ID });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Wallet did not switch to Anvil.");
  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["wallet_switchEthereumChain", "eth_chainId"]);
  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.results?.[0]?.status).toBe("error");
  expect(st.results?.[0]?.errorCode).toBe("chain_mismatch");
});

test("12. Connect rejected with 4001 is a rejection even when cause carries another code", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      connectBehavior: "reject_4001_with_cause",
    },
  ]);
  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Connection rejected in wallet.");
  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.results?.[0]?.status).toBe("rejected");
  expect(st.results?.[0]?.errorCode).toBe("4001");
});

test("13. A bad-checksum address from the wallet ends the operation as invalid_wallet_response", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: ["0x52908400098527886e0F7030069857D2E4169EE7"],
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);
  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText(
    "The wallet returned an address or chain ID Access Layer could not accept."
  );
  const st = await harness.send({ cmd: "state" });
  expect(st.walletState?.connected).toBe(false);
  expect(st.activeOperation).toBeUndefined();
  expect(st.results?.[0]?.status).toBe("error");
  expect(st.results?.[0]?.errorCode).toBe("invalid_wallet_response");
});

test("14. The bridge CSP is enforced by the browser: inline script does not run", async ({ page }) => {
  await installMockEIP6963Providers(page, []);
  const op = await harness.send({ cmd: "start_connect" });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("No EIP-6963 browser wallet detected.");
  const outcome = await page.evaluate(async () => {
    const w = window as unknown as Record<string, unknown>;
    let violation = "";
    document.addEventListener("securitypolicyviolation", (e) => {
      violation = (e as SecurityPolicyViolationEvent).effectiveDirective;
    });
    const el = document.createElement("script");
    el.textContent = "window.__inlineRan = true";
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 100));
    return { ran: w.__inlineRan === true, violation };
  });
  expect(outcome.ran).toBe(false);
  expect(outcome.violation).toMatch(/^script-src/);
});

const TOKEN_USDC = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238";
const RECIPIENT_CHECKSUM = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC";

async function assertOnlyAllowedTypedRPCMethods(page: Page): Promise<RecordedRPCCall[]> {
  const calls =
    (await page.evaluate(
      () => (window as unknown as Record<string, unknown>).__rpcCalls as RecordedRPCCall[] | undefined
    )) ?? [];
  for (const call of calls) {
    expect(
      ALLOWED_TYPED_RPC_METHODS.has(call.method),
      `Forbidden RPC method called: ${call.method}`
    ).toBe(true);
  }
  return calls;
}

test("15. KindSignTx verifies signer+chain (RNS-25) and decodes ERC-20 transfer before eth_sendTransaction", async ({
  page,
}) => {
  const txHash = "0x" + "ab".repeat(32);
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      sendTxHash: txHash,
    },
  ]);
  const op = await harness.send({
    cmd: "start_sign_erc20",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "eth_accounts",
    "eth_chainId",
    "eth_sendTransaction",
  ]);
  expect((calls[2]?.params?.[0] as { chainId?: string } | undefined)?.chainId).toBe(SEPOLIA_CHAIN_HEX);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.kind).toBe("sign_tx");
  expect(st.results?.[0]?.status).toBe("ok");
  expect(st.results?.[0]?.txHash).toBe(txHash);
});

test("15b. KindSignTx names the chain in eth_sendTransaction, so a wallet that moved after the guard refuses", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      chainAfterGuard: "0x1",
    },
  ]);
  const op = await harness.send({
    cmd: "start_sign_erc20",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction signing failed.");

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
  expect((calls[2]?.params?.[0] as { chainId?: string } | undefined)?.chainId).toBe(SEPOLIA_CHAIN_HEX);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]).toMatchObject({ kind: "sign_tx", status: "error", errorCode: "-32602" });
  expect(st.results?.[0]?.txHash).toBeUndefined();
});

test("16. KindSignTx RNS-25 guard blocks eth_sendTransaction when wallet switched to another account", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_SECOND_LOWER], // Wrong active account!
      chainIdHex: SEPOLIA_CHAIN_HEX,
    },
  ]);
  const op = await harness.send({
    cmd: "start_sign_erc20",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText(
    "Wallet active account does not match the approved sender."
  );

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts"]);
  expect(calls.some((c) => c.method === "eth_sendTransaction")).toBe(false);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("error");
  expect(st.results?.[0]?.errorCode).toBe("signer_mismatch");
});

test("17. KindSendBatch refuses cleanly with atomic_unsupported before calling wallet_sendCalls", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      atomicStatus: "unsupported",
    },
  ]);
  const op = await harness.send({
    cmd: "start_send_batch",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText(
    "Atomic batching is not supported by this wallet on this network."
  );

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "eth_accounts",
    "eth_chainId",
    "wallet_getCapabilities",
  ]);
  expect(calls.some((c) => c.method === "wallet_sendCalls")).toBe(false);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("atomic_unsupported");
});

test("18. KindSendBatch checks capabilities, calls wallet_sendCalls v2.0.0 atomicRequired, polls status", async ({
  page,
}) => {
  const batchHash = "0x" + "cd".repeat(32);
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      atomicStatus: "ready",
      batchCallId: "0xbatch7702",
      batchTxHash: batchHash,
    },
  ]);
  const op = await harness.send({
    cmd: "start_send_batch",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "eth_accounts",
    "eth_chainId",
    "wallet_getCapabilities",
    "wallet_sendCalls",
    "wallet_getCallsStatus",
    "wallet_getCallsStatus",
  ]);
  const sendArgs = calls.find((c) => c.method === "wallet_sendCalls")?.params?.[0] as Record<string, unknown>;
  expect(sendArgs.version).toBe("2.0.0");
  expect(sendArgs.atomicRequired).toBe(true);

  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.kind).toBe("send_batch");
  expect(st.results?.[0]?.status).toBe("ok");
  expect(st.results?.[0]?.batchCallId).toBe("0xbatch7702");
  expect(st.results?.[0]?.txHash).toBe(batchHash);
});

test("19. KindRequestGrant checks signer+chain (RNS-25) and submits ERC-7715 grant JSON", async ({
  page,
}) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      grantResponse: [{ context: "0xfeedface", chainId: SEPOLIA_CHAIN_HEX }],
    },
  ]);
  const op = await harness.send({
    cmd: "start_request_grant",
    from: ADDR_PRIMARY_CHECKSUM,
    session: ADDR_SECOND_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Spending permission granted.");

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "eth_accounts",
    "eth_chainId",
    "wallet_requestExecutionPermissions",
  ]);
  expect(calls[2]?.params).toEqual([{
    chainId: SEPOLIA_CHAIN_HEX,
    from: ADDR_PRIMARY_CHECKSUM,
    to: ADDR_SECOND_CHECKSUM,
    permission: {
      type: "erc20-token-periodic",
      isAdjustmentAllowed: false,
      data: {
        startTime: 1790000000,
        periodAmount: "0x2faf080",
        periodDuration: 86400,
        tokenAddress: TOKEN_USDC,
        justification: "Daily 50 USDC limit",
      },
    },
    rules: [
      { type: "expiry", data: { timestamp: 1792592000 } },
      { type: "payee", data: { addresses: [RECIPIENT_CHECKSUM] } },
    ],
  }]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.kind).toBe("request_grant");
  expect(st.results?.[0]?.status).toBe("ok");
  expect(st.results?.[0]?.rawGrantJson).toContain("0xfeedface");
});

for (const failure of [
  { code: -32603, message: "Permission processing failed", detail: "internal error" },
  { code: -32602, message: "Invalid permission parameters", detail: "request parameters" },
  { code: 4200, message: "Unsupported method", detail: "does not support" },
  { code: -32002, message: "Request pending", detail: "already pending" },
  { code: undefined, message: "<img src=x onerror=alert(1)>\nWallet failed", detail: "Retry from Access Layer" },
]) {
  test(`Grant failures expose a local diagnostic for ${failure.code ?? "unknown"}`, async ({ page }) => {
    await installMockEIP6963Providers(page, [{
      uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX, grantError: failure,
    }]);
    const op = await harness.send({ cmd: "start_request_grant", from: ADDR_PRIMARY_CHECKSUM,
      session: ADDR_SECOND_CHECKSUM, token: TOKEN_USDC, chainId: SEPOLIA_CHAIN_ID });
    expect(op.ok).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Permission grant request failed.");
    await expect(page.locator("#detail-text")).toContainText(failure.detail);
    await expect(page.locator("#detail-text")).toContainText(failure.message.replace(/\n/g, " "));
    if (failure.code !== undefined) await expect(page.locator("#detail-text")).toContainText(`Error code: ${failure.code}`);
    expect(await page.locator("#detail-text img").count()).toBe(0);
    await expect.poll(async () => (await harness.send({ cmd: "state" })).results?.length).toBe(1);
    const result = (await harness.send({ cmd: "state" })).results?.[0];
    expect(result?.status).toBe("error");
    expect(result?.errorCode).toBe(failure.code === undefined ? "grant_error" : String(failure.code));
    expect(JSON.stringify(result)).not.toContain(failure.message);
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    expect(calls.map((call) => call.method)).toEqual(["eth_accounts", "eth_chainId", "wallet_requestExecutionPermissions"]);
  });
}

// Trading (DA-84). The trader is the account the reference calldata pays.
const TRADER_LOWER = "0x90f79bf6eb2c4f870365e785982e1f101e93b906";
const TRADE_ROUTER_LOWER = "0x3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e";

test("21. A Uniswap V3 buy is decoded in the page and sent as one eth_sendTransaction", async ({ page }) => {
  const txHash = "0x" + "ef".repeat(32);
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: txHash },
  ]);
  const op = await harness.send({ cmd: "start_sign_trade" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toContainText("Trade 10000000000000000 base units of ETH for at least 445000000 base units of USDC");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(tx.to.toLowerCase()).toBe(TRADE_ROUTER_LOWER);
  expect(tx.value).toBe("0x2386f26fc10000");
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
  expect(st.results?.[0]?.txHash).toBe(txHash);
});

test("22. A Uniswap V3 sell is an exact approval plus the swap in one atomic batch", async ({ page }) => {
  const batchHash = "0x" + "fa".repeat(32);
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX,
      atomicStatus: "ready", batchCallId: "0xtrade7702", batchTxHash: batchHash,
    },
  ]);
  const op = await harness.send({ cmd: "start_batch_trade" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");
  await expect(page.locator("#op-meta")).toContainText("Approve and trade 100000000 base units of USDC");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const sendArgs = calls.find((c) => c.method === "wallet_sendCalls")?.params?.[0] as { atomicRequired: boolean; calls: { to: string }[] };
  expect(sendArgs.atomicRequired).toBe(true);
  expect(sendArgs.calls.map((c) => c.to.toLowerCase())).toEqual(["0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", TRADE_ROUTER_LOWER]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
  expect(st.results?.[0]?.txHash).toBe(batchHash);
});

test("Aave supply uses the reviewed Sepolia pool, asset and beneficiary", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "ef".repeat(32) },
  ]);
  const op = await harness.send({cmd: "start_lend_supply"});
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toContainText("supply 1000000 USDC base units");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find(c => c.method === "eth_sendTransaction")?.params?.[0] as Record<string,string>;
  expect(tx.to.toLowerCase()).toBe("0x6ae43d3271ff6888e7fc43fd7321a503ff738951");
  expect(tx.data.toLowerCase()).toBe("0x617ba037" + "94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8".padStart(64,"0") + "f4240".padStart(64,"0") + TRADER_LOWER.slice(2).padStart(64,"0") + "0".repeat(64));
});

// Lido staking on Ethereum Sepolia (DA-86): the page decodes each call
// against its own pinned stETH and wstETH addresses.
const SEPOLIA_STETH = "3e3fe7dbc6b4c189e7128855dd526361c49b40af";
const SEPOLIA_WSTETH = "b82381a3fbd3fafa77b3a7be693342618240067b";
const STAKE_UNITS = (10n ** 16n).toString(16).padStart(64, "0");
for (const [action, to, data, value] of [
  ["submit", SEPOLIA_STETH, "0xa1903eab" + "0".repeat(64), "0x2386f26fc10000"],
  ["approve", SEPOLIA_STETH, "0x095ea7b3" + SEPOLIA_WSTETH.padStart(64, "0") + STAKE_UNITS, "0x0"],
  ["wrap", SEPOLIA_WSTETH, "0xea598cb0" + STAKE_UNITS, "0x0"],
  ["unwrap", SEPOLIA_WSTETH, "0xde0e9a3e" + STAKE_UNITS, "0x0"],
] as const) {
  test(`Lido ${action} is decoded in the page and sent as the reviewed call`, async ({ page }) => {
    await installMockEIP6963Providers(page, [
      { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "ab".repeat(32) },
    ]);
    const op = await harness.send({cmd: `start_stake_${action}`});
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
    await expect(page.locator("#op-meta")).toContainText(`Lido Sepolia: ${action}`);
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    const tx = calls.find(c => c.method === "eth_sendTransaction")?.params?.[0] as Record<string,string>;
    expect(tx.to.toLowerCase()).toBe("0x" + to);
    expect(tx.data.toLowerCase()).toBe(data);
    expect(BigInt(tx.value ?? "0x0")).toBe(BigInt(value));
  });
}

// A wrap without its exact approval goes out as one atomic batch: the approval, then the wrap.
test("Lido approve and wrap are sent as one atomic batch", async ({ page }) => {
  const batchHash = "0x" + "5e".repeat(32);
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX,
      atomicStatus: "ready", batchCallId: "0xstakebatch", batchTxHash: batchHash },
  ]);
  const op = await harness.send({ cmd: "start_stake_batch" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const sendArgs = calls.find((c) => c.method === "wallet_sendCalls")?.params?.[0] as { atomicRequired: boolean; calls: { to: string; data: string }[] };
  expect(sendArgs.atomicRequired).toBe(true);
  expect(sendArgs.calls.map((c) => c.to.toLowerCase())).toEqual(["0x" + SEPOLIA_STETH, "0x" + SEPOLIA_WSTETH]);
  expect(sendArgs.calls[0].data.toLowerCase()).toBe("0x095ea7b3" + SEPOLIA_WSTETH.padStart(64, "0") + STAKE_UNITS);
  expect(sendArgs.calls[1].data.toLowerCase()).toBe("0xea598cb0" + STAKE_UNITS);
  const st = await harness.send({ cmd: "state" });
  const result = st.results?.find((r) => r.operationId === op.operationId);
  expect(result?.kind).toBe("send_batch");
  expect(result?.txHash).toBe(batchHash);
});

// Flash arbitrage, canonical bridges, and Circle CCTP (DA-87 to DA-90). The
// page holds its own pinned addresses and decoders for these kinds.
const FLASH_CREATE2 = "0x4e59b44847b379578588920ca78fbf26c0b4956c";
const FLASH_RUN_SELECTOR = "0x0ba90a59";
const CCTP_MESSENGER = "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa";
const CCTP_BURN_SELECTOR = "0x779b432d";
const OWNER_WORD = TRADER_LOWER.slice(2).padStart(64, "0");
const BRIDGE_CALL = "0x9a2ac6d5" + OWNER_WORD + (200000).toString(16).padStart(64, "0") + (96).toString(16).padStart(64, "0") + "0".repeat(64);

for (const [network, chainId, chainHex] of [["Ethereum Sepolia", 11155111, SEPOLIA_CHAIN_HEX], ["local Anvil", 31337, "0x7a69"]] as const) {
test(`Flash receiver deploy is decoded and submitted on ${network}`, async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: chainHex, sendTxHash: "0x" + "cd".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_flash_deploy", chainId });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText(
    `Deploy your flash-loan receiver at 0xc60f68db4416ccf2c63c64f630bdbd3d71a91214 (${network}).`
  );
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(tx.to.toLowerCase()).toBe(FLASH_CREATE2);
  expect(BigInt(tx.value ?? "0x0")).toBe(0n);
  expect(tx.data.toLowerCase().slice(0, 66)).toBe("0x" + OWNER_WORD);
  expect(tx.data.length).toBe(2 + 64 + 13368 + 64); // the pinned FlashArb creation code (Go checks the page constant)
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
});

test(`Flash arbitrage is decoded and submitted on ${network}`, async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: chainHex, sendTxHash: "0x" + "ce".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_flash_arb", chainId });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText(
    "Flash arbitrage: borrow 2000 USDC from Uniswap 0.3% pool, buy on 0.05% pool, sell on 0.01% pool; minimum profit 0.000001 USDC to 0x90f79bf6eb2c4f870365e785982e1f101e93b906."
  );
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(tx.data.toLowerCase().slice(0, 10)).toBe(FLASH_RUN_SELECTOR);
  expect(tx.data.length).toBe(2 + 8 + 9 * 64);
  expect(BigInt(tx.value ?? "0x0")).toBe(0n);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
});

}

// The page refuses what Go refuses even if such a session reaches it: a lone Morpho approval
// (TOB-09) and a flash loan from Balancer (TOB-24). Each rewritten call decodes on its own, so
// only those rules stop it, and the wallet is never asked to sign.
const word = (hex: string): string => hex.replace(/^0x/, "").padStart(64, "0");
for (const [name, rewrite] of [
  ["a lone Morpho approval", (s: Record<string, unknown>) => {
    const data = "0x095ea7b3" + word("d011ee229e7459ba1ddd22631ef7bf528d424a14") + word((5_000_000).toString(16));
    s.to = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
    s.valueHex = "0x0";
    s.dataHex = data;
    s.summary = { kind: "morpho_approve", asset: "USDC", amount: "5000000", decimals: 6, lpData: data };
  }],
  ["a flash loan from Balancer", (s: Record<string, unknown>) => {
    const h = String(s.dataHex).slice(2);
    s.dataHex = "0x" + h.slice(0, 8) + word("0") + word("0") + h.slice(8 + 128);
    s.summary = { ...(s.summary as Record<string, unknown>), source: "balancer", loanFee: 0 };
  }],
] as const) {
  test(`The page refuses ${name} in a single transaction`, async ({ page }) => {
    await installMockEIP6963Providers(page, [
      { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "cf".repeat(32) },
    ]);
    const op = await harness.send({ cmd: "start_flash_arb", chainId: 11155111 });
    expect(op.ok).toBe(true);
    await page.route("**/session", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      rewrite(body.signTx);
      await route.fulfill({ response, json: body });
    });
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction payload did not match reviewed summary.");
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    expect(calls.some((c) => c.method === "eth_sendTransaction")).toBe(false);
  });
}

for (const [dest, to] of [
  ["Base Sepolia", "0xfd0bf71f60660e2f608ed56e1659c450eb113120"],
  ["OP Sepolia", "0xfbb0621e0b23b5478b630bd55a5f21f67730b0f1"],
  ["Arbitrum Sepolia", "0xaae29b0366299461418f5324a79afc425be5ae21"],
] as const) {
  test(`Bridge deposit to ${dest} is decoded in the page and sent as the reviewed call`, async ({ page }) => {
    await installMockEIP6963Providers(page, [
      { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "cf".repeat(32) },
    ]);
    const op = await harness.send({ cmd: "start_bridge_deposit", dest });
    expect(op.ok).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
    const base = `Bridge 0.01 ETH from Ethereum Sepolia to ${dest}, to your same address 0x90f79bf6eb2c4f870365e785982e1f101e93b906.`;
    const feeLine = ` Includes up to 0.0000100000000182 ETH for Arbitrum fees, refunded to 0x90f79bf6eb2c4f870365e785982e1f101e93b906.`;
    await expect(page.locator("#op-meta")).toHaveText(dest === "Arbitrum Sepolia" ? base + feeLine : base);
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
    expect(tx.to.toLowerCase()).toBe(to);
    if (dest === "Arbitrum Sepolia") {
      expect(tx.data.toLowerCase().slice(0, 10)).toBe("0x6e6e8a6a");
      expect(BigInt(tx.value)).toBeGreaterThan(BigInt("10000000000000000"));
    } else {
      expect(tx.data.toLowerCase()).toBe(BRIDGE_CALL);
      expect(BigInt(tx.value)).toBe(BigInt("10000000000000000"));
    }
    const st = await harness.send({ cmd: "state" });
    expect(st.results?.[0]?.status).toBe("ok");
  });
}

test("Circle CCTP approval is decoded in the page and sent as the reviewed call", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "d0".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_cctp_approve" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText("Approve exactly 1 USDC for Circle's TokenMessengerV2.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(tx.to.toLowerCase()).toBe("0x1c7d4b196cb0c7b01d743fbc6116a902379c7238");
  expect(tx.data.toLowerCase()).toBe("0x095ea7b3" + CCTP_MESSENGER.slice(2).padStart(64, "0") + (1000000).toString(16).padStart(64, "0"));
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
});

test("Circle CCTP burn is decoded in the page and sent as the reviewed call", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "d1".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_cctp_burn" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText(
    "Send 1 USDC to Base Sepolia by Circle CCTP; Circle mints it to 0x90f79bf6eb2c4f870365e785982e1f101e93b906 and keeps up to 0.05 USDC."
  );
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(tx.to.toLowerCase()).toBe(CCTP_MESSENGER);
  expect(tx.data.toLowerCase().slice(0, 10)).toBe(CCTP_BURN_SELECTOR);
  expect(tx.data.length).toBe(2 + 8 + 10 * 64);
  expect(BigInt(tx.value ?? "0x0")).toBe(0n);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
});

test("GMX order switches to Arbitrum Sepolia, decodes the reviewed call, sends it, and switches back", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "e1".repeat(32) },
  ]);
  const op=await harness.send({cmd:"start_gmx_order"});expect(op.ok).toBe(true);await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  const calls=await assertOnlyAllowedTypedRPCMethods(page);const switches=calls.filter((c)=>c.method==="wallet_switchEthereumChain");
  expect(switches[0]?.params?.[0]).toEqual({chainId:"0x66eee"});expect(switches.at(-1)?.params?.[0]).toEqual({chainId:SEPOLIA_CHAIN_HEX});
  const tx=calls.find((c)=>c.method==="eth_sendTransaction")?.params?.[0] as Record<string,string>;
  expect(tx.to.toLowerCase()).toBe("0x3fb6d5429612588510341ea60aacc282db264295");expect(tx.data.slice(0,10)).toBe("0xac9650d8");expect(BigInt(tx.value)).toBe(5500000000000000n);
  const st=await harness.send({cmd:"state"});expect(st.results?.[0]?.status).toBe("ok");expect(st.results?.[0]?.targetChainId).toBe(421614);
});

test("Real-priced GMX order is verified against target chain before switching from Ethereum Sepolia", async ({ page }) => {
  const realOwner = "0x3884d7c9ba39c00ce28b5f8bd26102cd057fb9e4";
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [realOwner], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "e2".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_gmx_real_order" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText(
    "Open a long GMX position with 0.005 ETH collateral, size 16.6911125418 USD, acceptable price 1685.8023667218 USD, execution fee 0.00043551055548 ETH on Arbitrum Sepolia."
  );
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const switchIndex = calls.findIndex((c) => c.method === "wallet_switchEthereumChain" && c.params?.[0]?.chainId === "0x66eee");
  const chainCheckIndex = calls.findIndex((c, i) => i > switchIndex && c.method === "eth_chainId");
  const sendIndex = calls.findIndex((c) => c.method === "eth_sendTransaction");
  expect(switchIndex).toBeGreaterThanOrEqual(0);
  expect(chainCheckIndex).toBeGreaterThan(switchIndex);
  expect(sendIndex).toBeGreaterThan(chainCheckIndex);
  const tx = calls[sendIndex].params?.[0] as Record<string, string>;
  expect(tx.from.toLowerCase()).toBe(realOwner);
  expect(tx.to.toLowerCase()).toBe("0x3fb6d5429612588510341ea60aacc282db264295");
  expect(BigInt(tx.value)).toBe(5435510555480000n);
  const switches = calls.filter((c) => c.method === "wallet_switchEthereumChain");
  expect(switches.at(-1)?.params?.[0]).toEqual({ chainId: SEPOLIA_CHAIN_HEX });
});

test("GMX page reports the exact failed payload check", async ({ page }) => {
  const realOwner = "0x3884d7c9ba39c00ce28b5f8bd26102cd057fb9e4";
  const errors: string[] = [];
  page.on("console", (message) => {
    if (message.type() === "error") errors.push(message.text());
  });
  await installMockEIP6963Providers(page, [
    { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [realOwner], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "e3".repeat(32) },
  ]);
  const op = await harness.send({ cmd: "start_gmx_real_order" });
  expect(op.ok).toBe(true);
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    body.signTx.dataHex = body.signTx.dataHex.replace(
      "1b8ac606de71686fd2a1aedecb6e0efba28909a2",
      "1b8ac606de71686fd2a1aedefb6e0efba28909a2"
    );
    await route.fulfill({ response, json: body });
  });
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction payload did not match reviewed summary.");
  expect(errors).toContain("Wallet payload check failed: gmx_order_order_vault");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.some((c) => c.method === "wallet_switchEthereumChain")).toBe(false);
  expect(calls.some((c) => c.method === "eth_sendTransaction")).toBe(false);
  const state = await harness.send({ cmd: "state" });
  expect(state.results?.[0]?.errorCode).toBe("payload_mismatch_gmx_order_order_vault");
});

test("GMX sends a buffered maxFeePerGas that clears a base-fee bump between quote and send", async ({ page }) => {
  const realOwner = "0x3884d7c9ba39c00ce28b5f8bd26102cd057fb9e4";
  // The real rejection had maxFeePerGas 20,022,000 and base fee 20,044,000.
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [realOwner],
      chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "e5".repeat(32),
      minMaxFeePerGas: "20044000",
    },
  ]);
  const op = await harness.send({ cmd: "start_gmx_real_order" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const tx = calls.find((c) => c.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
  expect(BigInt(tx.maxFeePerGas)).toBe(24026400n);
  expect(BigInt(tx.maxFeePerGas)).toBeGreaterThan(20044000n);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("ok");
});

test("GMX 4902 shows the pinned Arbitrum Sepolia add-network steps and records the wallet message", async ({ page }) => {
  const realOwner = "0x3884d7c9ba39c00ce28b5f8bd26102cd057fb9e4";
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [realOwner],
      chainIdHex: SEPOLIA_CHAIN_HEX, switchBehavior: "unrecognized_4902",
      sendTxHash: "0x" + "e4".repeat(32),
    },
  ]);
  const op = await harness.send({ cmd: "start_gmx_real_order" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Arbitrum Sepolia is not in your wallet.");
  await expect(page.locator("#detail-text")).toContainText("RPC URL: enter your own RPC URL");
  await expect(page.locator("#detail-text")).toContainText("Chain ID: 421614 (0x66eee)");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.some((c) => c.method === "eth_sendTransaction")).toBe(false);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.errorCode).toBe("4902");
  expect(st.results?.[0]?.errorMessage).toBe("Unrecognized chain ID");
});

test("GMX records the wallet's own code and message when the signature fails", async ({ page }) => {
  const realOwner = "0x3884d7c9ba39c00ce28b5f8bd26102cd057fb9e4";
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [realOwner],
      chainIdHex: SEPOLIA_CHAIN_HEX, sendTxError: { code: -32000, message: "User denied transaction signature." },
    },
  ]);
  const op = await harness.send({ cmd: "start_gmx_real_order" });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction signing failed.");
  await expect(page.locator("#detail-text")).toContainText("The wallet reported: User denied transaction signature.");
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.errorCode).toBe("-32000");
  expect(st.results?.[0]?.errorMessage).toBe("User denied transaction signature.");
});

// A tampered recipient in the session summary must be refused before any
// wallet RPC, for every new kind.
for (const [cmd, label] of [
  ["start_flash_deploy", "flash deploy"],
  ["start_flash_arb", "flash arbitrage"],
  ["start_bridge_deposit", "bridge deposit"],
  ["start_cctp_burn", "CCTP burn"],
] as const) {
  test(`A tampered recipient refuses the ${label} before the wallet sees it`, async ({ page }) => {
    await installMockEIP6963Providers(page, [
      { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "d2".repeat(32) },
    ]);
    const op = await harness.send({ cmd, dest: "Base Sepolia" });
    expect(op.ok).toBe(true);
    await page.route("**/session", async (route) => {
      const resp = await route.fetch();
      const body = await resp.json();
      if (body?.signTx?.summary) {
        body.signTx.summary.recipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc";
      }
      await route.fulfill({ response: resp, json: body });
    });
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction payload did not match reviewed summary.");
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    expect(calls.some((c) => c.method === "eth_sendTransaction")).toBe(false);
    const st = await harness.send({ cmd: "state" });
    expect(st.results?.[0]?.errorCode).toBe("payload_summary_mismatch");
  });
}

for (const fixture of [
  { command: "start_lp_collect", name: "V3 LP collect", selector: "0xfc6f7865", target: "0x1238536071e1c677a632429e3655c799b22cda52" },
]) {
  test(`${fixture.name} is decoded and submitted on Ethereum Sepolia`, async ({ page }) => {
    await installMockEIP6963Providers(page, [
      { uuid: "mm", name: "MockMask", rdns: "io.mockmask", accounts: [TRADER_LOWER], chainIdHex: SEPOLIA_CHAIN_HEX, sendTxHash: "0x" + "ef".repeat(32) },
    ]);
    const op = await harness.send({ cmd: fixture.command });
    expect(op.ok).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    const tx = calls.find((item) => item.method === "eth_sendTransaction")?.params?.[0] as Record<string, string>;
    expect(tx.to.toLowerCase()).toBe(fixture.target);
    expect(tx.data.slice(0, 10)).toBe(fixture.selector);
  });
}

// KindDisableGrant: one DelegationManager.disableDelegation call that revokes a grant.
// The harness builds the calldata with build.Disable for a delegation signed by the sender.

const DELEGATION_MANAGER = "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3";
const DISABLE_REFUSED = "Revoke request did not match the reviewed grant.";
// "0x" + selector + head offset word + delegate word: the delegator word starts here.
const DELEGATOR_WORD_AT = 2 + 8 + 64 + 64;

interface SessionDisableGrant {
  from: string;
  to: string;
  valueHex: string;
  dataHex: string;
  gasHex: string;
  delegate: string;
  terms: {
    asset: string;
    amount: string;
    recipient: string;
    decimals: number;
    periodSeconds: number;
    expiresAt: number;
  };
}

function sepoliaWallet(overrides: Partial<MockProviderConfig> = {}): MockProviderConfig {
  return {
    uuid: "mm",
    name: "MockMask",
    rdns: "io.mockmask",
    accounts: [ADDR_PRIMARY_LOWER],
    chainIdHex: SEPOLIA_CHAIN_HEX,
    ...overrides,
  };
}

function startDisableGrant(x402 = false): Promise<HarnessResponse & { dataHex?: string }> {
  return harness.send({ cmd: "start_disable_grant", from: ADDR_PRIMARY_CHECKSUM, chainId: SEPOLIA_CHAIN_ID, x402 });
}

// Rewrites the /session response between Go and the page, so the page receives a
// session that Go's StartDisableGrant never validated.
async function tamperDisableSession(page: Page, mutate: (s: SessionDisableGrant) => void): Promise<void> {
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { disableGrant: SessionDisableGrant };
    mutate(body.disableGrant);
    await route.fulfill({ response, json: body });
  });
}

async function expectDisableRefused(page: Page, errorCode: string): Promise<void> {
  await expect(page.locator("#status-text")).toHaveText(DISABLE_REFUSED);
  await expect(page.locator("#detail-text")).toHaveText("No wallet signature was requested.");
  await expect(page.locator("#call-card")).toBeHidden();
  expect(await assertOnlyAllowedTypedRPCMethods(page)).toEqual([]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "disable_grant", status: "error", errorCode });
  expect(st.results?.[0]?.txHash).toBeUndefined();
}

test("disable_grant shows the terms and sends one call", async ({ page }) => {
  const txHash = "0x" + "d1".repeat(32);
  await installMockEIP6963Providers(page, [sepoliaWallet({ sendTxHash: txHash })]);
  const op = await startDisableGrant();
  expect(op.ok, op.error).toBe(true);
  expect(op.dataHex).toMatch(/^0x49934047[0-9a-f]+$/);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");

  await expect(page.locator("#op-meta")).toHaveText("Requested action: Revoke a spending permission on Sepolia");
  await expect(page.locator("#call-card")).toBeVisible();
  await expect(page.locator("#call-summary")).toHaveText(
    `Revoke the spending permission you gave to session key ${ADDR_SECOND_CHECKSUM}`
  );
  await expect(page.locator("#call-detail")).toHaveText(
    `Terms from Access Layer: up to 50 USDC every 1 day to ${RECIPIENT_CHECKSUM}, until 2026-10-21 14:13:20 UTC.`
  );
  await expect(page.locator("#call-tokens")).toBeHidden();
  await expect(page.locator("#call-target")).toHaveText(`Contract: DelegationManager ${DELEGATION_MANAGER}`);

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
  expect(calls[2]?.params).toEqual([
    {
      from: ADDR_PRIMARY_CHECKSUM,
      to: DELEGATION_MANAGER,
      value: "0x0",
      data: op.dataHex,
      gas: "0x15f90",
      chainId: SEPOLIA_CHAIN_HEX,
    },
  ]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "disable_grant", status: "ok", txHash });
});

test("disable_grant shows an x402 budget without a recipient", async ({ page }) => {
  const txHash = "0x" + "d2".repeat(32);
  await installMockEIP6963Providers(page, [sepoliaWallet({ sendTxHash: txHash })]);
  const op = await startDisableGrant(true);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#call-summary")).toContainText("Revoke the x402 budget");
  await expect(page.locator("#call-detail")).toHaveText(
    "Terms from Access Layer: up to 50 USDC every 1 day for x402 payments, until 2026-10-21 14:13:20 UTC."
  );
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
  expect(calls[2]?.params).toEqual([{
    from: ADDR_PRIMARY_CHECKSUM, to: DELEGATION_MANAGER, value: "0x0", data: op.dataHex, gas: "0x15f90", chainId: SEPOLIA_CHAIN_HEX,
  }]);
});

test("disable_grant refuses x402 display terms that disagree with the budget period", async ({ page }) => {
  await installMockEIP6963Providers(page, [sepoliaWallet()]);
  await tamperDisableSession(page, (s) => { s.terms.periodSeconds *= 2; });
  const op = await startDisableGrant(true);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expectDisableRefused(page, "invalid_grant_terms");
});

test("disable_grant refuses a forged target", async ({ page }) => {
  await installMockEIP6963Providers(page, [sepoliaWallet()]);
  await tamperDisableSession(page, (s) => {
    s.to = TOKEN_USDC;
  });
  const op = await startDisableGrant();
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expectDisableRefused(page, "disable_target_mismatch");
});

const forgedDisableSessions: Array<{ name: string; errorCode: string; mutate: (s: SessionDisableGrant) => void }> = [
  { name: "a non-zero value", errorCode: "disable_value_nonzero", mutate: (s) => void (s.valueHex = "0x1") },
  { name: "a value that is not a quantity", errorCode: "disable_value_nonzero", mutate: (s) => void (s.valueHex = "0x00") },
  {
    name: "another account's delegation",
    errorCode: "delegator_not_sender",
    mutate: (s) =>
      void (s.dataHex =
        s.dataHex.slice(0, DELEGATOR_WORD_AT) +
        RECIPIENT_CHECKSUM.slice(2).toLowerCase().padStart(64, "0") +
        s.dataHex.slice(DELEGATOR_WORD_AT + 64)),
  },
  { name: "another sender", errorCode: "delegator_not_sender", mutate: (s) => void (s.from = ADDR_SECOND_CHECKSUM) },
  { name: "a trailing byte", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex += "00") },
  { name: "a trailing word", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex += "00".repeat(32)) },
  {
    name: "another selector",
    errorCode: "calldata_not_canonical",
    mutate: (s) => void (s.dataHex = "0xcef6d209" + s.dataHex.slice(10)),
  },
  {
    name: "a moved tuple",
    errorCode: "calldata_not_canonical",
    mutate: (s) => void (s.dataHex = s.dataHex.slice(0, 10) + (0x40).toString(16).padStart(64, "0") + s.dataHex.slice(74)),
  },
  { name: "a truncated call", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = s.dataHex.slice(0, -2)) },
  { name: "a gas hint below 21000", errorCode: "invalid_gas_hint", mutate: (s) => void (s.gasHex = "0x5207") },
  { name: "a gas hint above 2^24", errorCode: "invalid_gas_hint", mutate: (s) => void (s.gasHex = "0x1000001") },
  { name: "a gas hint with a leading zero", errorCode: "invalid_gas_hint", mutate: (s) => void (s.gasHex = "0x015f90") },
  { name: "another session key", errorCode: "payload_view_mismatch", mutate: (s) => void (s.delegate = RECIPIENT_CHECKSUM) },
  { name: "a zero amount", errorCode: "invalid_grant_terms", mutate: (s) => void (s.terms.amount = "0") },
  { name: "the sender as payee", errorCode: "invalid_grant_terms", mutate: (s) => void (s.terms.recipient = ADDR_PRIMARY_CHECKSUM) },
  { name: "markup as the asset", errorCode: "invalid_grant_terms", mutate: (s) => void (s.terms.asset = "<b>USDC</b>") },
  { name: "78 decimals", errorCode: "invalid_grant_terms", mutate: (s) => void (s.terms.decimals = 78) },
];

for (const forged of forgedDisableSessions) {
  test(`disable_grant refuses a session with ${forged.name}`, async ({ page }) => {
    await installMockEIP6963Providers(page, [sepoliaWallet()]);
    await tamperDisableSession(page, forged.mutate);
    const op = await startDisableGrant();
    expect(op.ok, op.error).toBe(true);
    await page.goto(op.url!);
    await expectDisableRefused(page, forged.errorCode);
  });
}

test("disable_grant reports a wallet rejection", async ({ page }) => {
  await installMockEIP6963Providers(page, [sepoliaWallet({ sendTxReject: true })]);
  const op = await startDisableGrant();
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction rejected in wallet.");
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "disable_grant", status: "rejected", errorCode: "4001" });
});

// KindSignCall: one typed DeFi call per operation. The tests below build the calldata
// by hand, pass it through Go's StartSignCall over the pinned Anvil registries, and read
// what the page shows and sends.

const WETH = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2";
const USDC = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48";
const DAI = "0x6B175474E89094C44Da98b954EedeAC495271d0F";
const STETH = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84";
const WSTETH = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0";
const SWAP_ROUTER = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45";
const V2_ROUTER = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D";
const AAVE_POOL = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2";
const DEPOSIT_POOL = "0xCE15294273CFb9D9b628F4D61636623decDF4fdC";
// The harness clock starts at 2026-11-22 12:00:00 UTC, and the page clock is fixed there.
const PAGE_NOW = Date.parse("2026-11-22T12:00:00Z");
const SWAP_DEADLINE = 1795352400n; // 2026-11-22 13:00:00 UTC
const SWAP_DETAIL = "Proceeds go to your own account. Expires 2026-11-22 13:00:00 UTC, in 1 hour.";
const UINT256_MAX = (1n << 256n) - 1n;
const CALL_REFUSED = "Contract call did not match the reviewed plan step.";
const GAS_HEX = "0x249f0"; // the harness gas hint, 150000
// SwapRouter02 multicall: "0x", selector, five head words, inner selector.
const INNER_WORDS_AT = 2 + 8 + 5 * 64 + 8;

interface SignCallCase {
  name: string;
  to: string;
  valueWei: bigint;
  data: string;
  view: CallView;
  summary: string;
  detail?: string;
  tokens?: string;
}

// One 32-byte ABI word: an integer, or an address left-padded with zeros.
function abiWord(value: bigint | string): string {
  const hex = typeof value === "bigint" ? value.toString(16) : value.slice(2).toLowerCase();
  return hex.padStart(64, "0");
}

function calldata(selector: string, ...words: (bigint | string)[]): string {
  return "0x" + selector + words.map(abiWord).join("");
}

function withWord(dataHex: string, index: number, value: bigint | string): string {
  const start = 10 + index * 64;
  return dataHex.slice(0, start) + abiWord(value) + dataHex.slice(start + 64);
}

function withInnerWord(dataHex: string, index: number, value: bigint | string): string {
  const start = INNER_WORDS_AT + index * 64;
  return dataHex.slice(0, start) + abiWord(value) + dataHex.slice(start + 64);
}

// multicall(deadline, [inner]) with canonical offsets and the inner call padded to a word.
function multicall(deadline: bigint, inner: string): string {
  const body = inner.slice(2);
  const length = body.length / 2;
  const padded = body + "0".repeat((64 - (body.length % 64)) % 64);
  return calldata("5ae401dc", deadline, 0x40n, 1n, 0x20n, BigInt(length)) + padded;
}

function signCallCases(owner: string): SignCallCase[] {
  const usdc: TokenView = { address: USDC, symbol: "USDC", decimals: 6 };
  const weth: TokenView = { address: WETH, symbol: "WETH", decimals: 18 };
  const steth: TokenView = { address: STETH, symbol: "stETH", decimals: 18 };
  return [
    {
      name: "erc20_approve",
      to: USDC,
      valueWei: 0n,
      data: calldata("095ea7b3", SWAP_ROUTER, 100_000_000n),
      view: { kind: "erc20_approve", target: USDC, venue: "Uniswap v3", venueContract: SWAP_ROUTER, token: usdc, spender: SWAP_ROUTER, amount: "100000000" },
      summary: "Approve Uniswap v3 to spend exactly 100 USDC",
      detail: `Spender: ${SWAP_ROUTER}`,
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "erc20_approve revoke",
      to: USDC,
      valueWei: 0n,
      data: calldata("095ea7b3", AAVE_POOL, 0n),
      view: { kind: "erc20_approve", target: USDC, venue: "Aave v3", venueContract: AAVE_POOL, token: usdc, spender: AAVE_POOL, amount: "0" },
      summary: "Revoke Aave v3's permission to spend USDC",
      detail: `Spender: ${AAVE_POOL}`,
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "erc20_approve revoke of an unlisted spender",
      to: USDC,
      valueWei: 0n,
      data: calldata("095ea7b3", RECIPIENT_CHECKSUM, 0n),
      view: { kind: "erc20_approve", target: USDC, token: usdc, spender: RECIPIENT_CHECKSUM, amount: "0" },
      summary: "Revoke the permission of an unlisted spender to spend USDC",
      detail: `Spender: ${RECIPIENT_CHECKSUM}`,
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "weth_deposit",
      to: WETH,
      valueWei: 500_000_000_000_000_000n,
      data: "0xd0e30db0",
      view: { kind: "weth_deposit", target: WETH, amount: "500000000000000000" },
      summary: "Wrap 0.5 ETH into WETH",
    },
    {
      name: "weth_withdraw",
      to: WETH,
      valueWei: 0n,
      data: calldata("2e1a7d4d", 250_000_000_000_000_000n),
      view: { kind: "weth_withdraw", target: WETH, amount: "250000000000000000" },
      summary: "Unwrap 0.25 WETH into ETH",
    },
    {
      name: "uniswap_v3_exact_in",
      to: SWAP_ROUTER,
      valueWei: 0n,
      data: multicall(SWAP_DEADLINE, calldata("04e45aaf", USDC, WETH, 500n, owner, 100_000_000n, 31_200_000_000_000_000n, 0n)),
      view: {
        kind: "uniswap_v3_exact_in",
        target: SWAP_ROUTER,
        venue: "Uniswap v3",
        venueContract: SWAP_ROUTER,
        tokenIn: usdc,
        tokenOut: weth,
        recipient: owner,
        amountIn: "100000000",
        minOut: "31200000000000000",
        fee: 500,
        deadline: SWAP_DEADLINE.toString(),
      },
      summary: "Swap exactly 100 USDC for at least 0.0312 WETH (Uniswap v3, fee 0.05%)",
      detail: SWAP_DETAIL,
      tokens: `Tokens: USDC ${USDC}, WETH ${WETH}`,
    },
    {
      name: "uniswap_v3_exact_out",
      to: SWAP_ROUTER,
      valueWei: 0n,
      data: multicall(SWAP_DEADLINE, calldata("5023b4df", USDC, WETH, 3000n, owner, 50_000_000_000_000_000n, 170_000_000n, 0n)),
      view: {
        kind: "uniswap_v3_exact_out",
        target: SWAP_ROUTER,
        venue: "Uniswap v3",
        venueContract: SWAP_ROUTER,
        tokenIn: usdc,
        tokenOut: weth,
        recipient: owner,
        amountOut: "50000000000000000",
        maxIn: "170000000",
        fee: 3000,
        deadline: SWAP_DEADLINE.toString(),
      },
      summary: "Swap at most 170 USDC for exactly 0.05 WETH (Uniswap v3, fee 0.3%)",
      detail: SWAP_DETAIL,
      tokens: `Tokens: USDC ${USDC}, WETH ${WETH}`,
    },
    {
      name: "uniswap_v2_eth_for_tokens",
      to: V2_ROUTER,
      valueWei: 500_000_000_000_000_000n,
      data: calldata("7ff36ab5", 1_500_000_000n, 128n, owner, SWAP_DEADLINE, 2n, WETH, USDC),
      view: {
        kind: "uniswap_v2_eth_for_tokens",
        target: V2_ROUTER,
        venue: "Uniswap v2",
        venueContract: V2_ROUTER,
        tokenIn: weth,
        tokenOut: usdc,
        recipient: owner,
        amountIn: "500000000000000000",
        minOut: "1500000000",
        deadline: SWAP_DEADLINE.toString(),
      },
      summary: "Swap exactly 0.5 ETH for at least 1500 USDC (Uniswap v2)",
      detail: SWAP_DETAIL,
      tokens: `Tokens: WETH ${WETH}, USDC ${USDC}`,
    },
    {
      name: "uniswap_v2_tokens_for_eth",
      to: V2_ROUTER,
      valueWei: 0n,
      data: calldata("18cbafe5", 1_500_000_000n, 490_000_000_000_000_000n, 160n, owner, SWAP_DEADLINE, 2n, USDC, WETH),
      view: {
        kind: "uniswap_v2_tokens_for_eth",
        target: V2_ROUTER,
        venue: "Uniswap v2",
        venueContract: V2_ROUTER,
        tokenIn: usdc,
        tokenOut: weth,
        recipient: owner,
        amountIn: "1500000000",
        minOut: "490000000000000000",
        deadline: SWAP_DEADLINE.toString(),
      },
      summary: "Swap exactly 1500 USDC for at least 0.49 ETH (Uniswap v2)",
      detail: SWAP_DETAIL,
      tokens: `Tokens: USDC ${USDC}, WETH ${WETH}`,
    },
    {
      name: "aave_supply",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("617ba037", USDC, 500_000_000n, owner, 0n),
      view: { kind: "aave_supply", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: usdc, onBehalfOf: owner, amount: "500000000" },
      summary: "Supply 500 USDC to Aave v3 for your own account",
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "aave_withdraw",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("69328dec", USDC, 250_500_000n, owner),
      view: { kind: "aave_withdraw", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: usdc, recipient: owner, amount: "250500000" },
      summary: "Withdraw 250.5 USDC from Aave v3 to your own account",
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "aave_withdraw max",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("69328dec", USDC, UINT256_MAX, owner),
      view: { kind: "aave_withdraw", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: usdc, recipient: owner, max: true },
      summary: "Withdraw your entire USDC balance from Aave v3 to your own account",
      tokens: `Token: USDC ${USDC}`,
    },
    {
      name: "aave_borrow",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("a415bcad", WETH, 10_000_000_000_000_000n, 2n, 0n, owner),
      view: { kind: "aave_borrow", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: weth, onBehalfOf: owner, amount: "10000000000000000" },
      summary: "Borrow 0.01 WETH from Aave v3 for your own account (variable rate)",
      tokens: `Token: WETH ${WETH}`,
    },
    {
      name: "aave_repay",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("573ade81", WETH, 10_000_000_000_000_001n, 2n, owner),
      view: { kind: "aave_repay", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: weth, onBehalfOf: owner, amount: "10000000000000001" },
      summary: "Repay 0.010000000000000001 WETH to Aave v3 for your own account",
      tokens: `Token: WETH ${WETH}`,
    },
    {
      name: "aave_repay max",
      to: AAVE_POOL,
      valueWei: 0n,
      data: calldata("573ade81", WETH, UINT256_MAX, 2n, owner),
      view: { kind: "aave_repay", target: AAVE_POOL, venue: "Aave v3", venueContract: AAVE_POOL, token: weth, onBehalfOf: owner, max: true },
      summary: "Repay your entire WETH debt to Aave v3 for your own account",
      tokens: `Token: WETH ${WETH}`,
    },
    {
      name: "lido_submit",
      to: STETH,
      valueWei: 1_000_000_000_000_000_000n,
      data: calldata("a1903eab", 0n),
      view: { kind: "lido_submit", target: STETH, amount: "1000000000000000000" },
      summary: "Stake 1 ETH with Lido for stETH",
    },
    {
      name: "lido_stake_wrap",
      to: WSTETH,
      valueWei: 1_000_000_000_000_000_000n,
      data: "0x",
      view: { kind: "lido_stake_wrap", target: WSTETH, amount: "1000000000000000000" },
      summary: "Stake 1 ETH with Lido for wstETH",
    },
    {
      name: "wsteth_wrap",
      to: WSTETH,
      valueWei: 0n,
      data: calldata("ea598cb0", 2_000_000_000_000_000_000n),
      view: { kind: "wsteth_wrap", target: WSTETH, token: steth, amount: "2000000000000000000" },
      summary: "Wrap 2 stETH into wstETH",
      tokens: `Token: stETH ${STETH}`,
    },
    {
      name: "rocketpool_deposit",
      to: DEPOSIT_POOL,
      valueWei: 1_000_000_000_000_000_000n,
      data: "0xd0e30db0",
      view: { kind: "rocketpool_deposit", target: DEPOSIT_POOL, amount: "1000000000000000000" },
      summary: "Deposit 1 ETH into Rocket Pool for rETH",
    },
  ];
}

function signCallCase(name: string): SignCallCase {
  const found = signCallCases(ADDR_PRIMARY_CHECKSUM).find((c) => c.name === name);
  if (!found) {
    throw new Error(`no sign call case named ${name}`);
  }
  return found;
}

function anvilWallet(overrides: Partial<MockProviderConfig> = {}): MockProviderConfig {
  return {
    uuid: "mm",
    name: "MockMask",
    rdns: "io.mockmask",
    accounts: [ADDR_PRIMARY_LOWER],
    chainIdHex: ANVIL_CHAIN_HEX,
    ...overrides,
  };
}

function startSignCall(c: SignCallCase): Promise<HarnessResponse> {
  return harness.send({
    cmd: "start_sign_call",
    from: ADDR_PRIMARY_CHECKSUM,
    to: c.to,
    chainId: ANVIL_CHAIN_ID,
    valueWei: c.valueWei.toString(),
    dataHex: c.data,
    view: c.view,
  });
}

// Rewrites the /session response between Go and the page, so the page receives a
// session that Go's StartSignCall never validated.
async function tamperSession(page: Page, mutate: (signCall: SessionSignCall) => void): Promise<void> {
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { signCall: SessionSignCall };
    mutate(body.signCall);
    await route.fulfill({ response, json: body });
  });
}

async function openTamperedSignCall(
  page: Page,
  name: string,
  mutate: (signCall: SessionSignCall) => void
): Promise<void> {
  await installMockEIP6963Providers(page, [anvilWallet()]);
  await page.clock.setFixedTime(PAGE_NOW);
  await tamperSession(page, mutate);
  const op = await startSignCall(signCallCase(name));
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
}

// The page must refuse before any wallet RPC and report the typed error to Go.
async function expectSignCallRefused(page: Page, errorCode: string): Promise<void> {
  await expect(page.locator("#status-text")).toHaveText(CALL_REFUSED);
  await expect(page.locator("#detail-text")).toHaveText("No wallet signature was requested.");
  await expect(page.locator("#call-card")).toBeHidden();
  expect(await assertOnlyAllowedTypedRPCMethods(page)).toEqual([]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "sign_call", status: "error", errorCode });
  expect(st.results?.[0]?.txHash).toBeUndefined();
}

for (const c of signCallCases(ADDR_PRIMARY_CHECKSUM)) {
  test(`sign_call sends gas and the exact data: ${c.name}`, async ({ page }) => {
    const txHash = "0x" + "ce".repeat(32);
    await installMockEIP6963Providers(page, [anvilWallet({ sendTxHash: txHash })]);
    await page.clock.setFixedTime(PAGE_NOW);
    const op = await startSignCall(c);
    expect(op.ok, op.error).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");

    await expect(page.locator("#op-meta")).toHaveText("Requested action: Sign one contract call on Anvil");
    await expect(page.locator("#call-card")).toBeVisible();
    await expect(page.locator("#call-summary")).toHaveText(c.summary);
    if (c.detail) {
      await expect(page.locator("#call-detail")).toHaveText(c.detail);
    } else {
      await expect(page.locator("#call-detail")).toBeHidden();
    }
    if (c.tokens) {
      await expect(page.locator("#call-tokens")).toHaveText(c.tokens);
    } else {
      await expect(page.locator("#call-tokens")).toBeHidden();
    }
    await expect(page.locator("#call-target")).toHaveText(`Contract: ${c.to}`);

    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    expect(calls.map((call) => call.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
    expect(calls[2]?.params).toEqual([
      {
        from: ADDR_PRIMARY_CHECKSUM,
        to: c.to,
        value: "0x" + c.valueWei.toString(16),
        data: c.data,
        gas: GAS_HEX,
        chainId: ANVIL_CHAIN_HEX,
      },
    ]);

    const st = await harness.send({ cmd: "state" });
    expect(st.results).toHaveLength(1);
    expect(st.results?.[0]).toMatchObject({
      kind: "sign_call",
      status: "ok",
      address: ADDR_PRIMARY_CHECKSUM,
      chainId: ANVIL_CHAIN_ID,
      txHash,
    });
  });
}

// A step of calls sent one at a time says which step it is, from the step Go put in the
// session.
test("sign_call names its step among calls sent one at a time", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet()]);
  await page.clock.setFixedTime(PAGE_NOW);
  const c = signCallCase("erc20_approve");
  const op = await harness.send({
    cmd: "start_sign_call",
    from: ADDR_PRIMARY_CHECKSUM,
    to: c.to,
    chainId: ANVIL_CHAIN_ID,
    valueWei: c.valueWei.toString(),
    dataHex: c.data,
    view: c.view,
    step: { index: 1, count: 2 },
  });
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#op-meta")).toHaveText("Requested action: Sign step 1 of 2 of the calls sent one at a time on Anvil");
  await expect(page.locator("#call-summary")).toHaveText(`Step 1 of 2: ${c.summary}`);
});

test("sign_call refuses a session whose step lies outside its count", async ({ page }) => {
  await openTamperedSignCall(page, "erc20_approve", (s) => void (s.step = { index: 3, count: 2 }));
  await expectSignCallRefused(page, "invalid_session_payload");
});

test("sign_call refuses a swap to another recipient", async ({ page }) => {
  // The calldata and the view agree with each other: only the recipient is another account.
  await openTamperedSignCall(page, "uniswap_v3_exact_in", (s) => {
    s.dataHex = withInnerWord(s.dataHex, 3, ADDR_SECOND_CHECKSUM);
    s.view.recipient = ADDR_SECOND_CHECKSUM;
  });
  await expectSignCallRefused(page, "calldata_not_canonical");
});

// Each entry changes the payload, the view or a table after Go's check. Go validated
// the untouched session, so only the page's own decoder stands between this and the wallet.
const SESSION_TAMPERS: {
  name: string;
  of: string;
  errorCode: string;
  mutate: (signCall: SessionSignCall) => void;
}[] = [
  { name: "approve amount raised in the calldata", of: "erc20_approve", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 1, 100_000_000_000n)) },
  { name: "approve amount set to uint256 max", of: "erc20_approve", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 1, UINT256_MAX)) },
  { name: "approve spender replaced in the calldata", of: "erc20_approve", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 0, ADDR_SECOND_CHECKSUM)) },
  { name: "approve sent to a token outside the table", of: "erc20_approve", errorCode: "calldata_not_canonical", mutate: (s) => void (s.to = DAI) },
  { name: "approve selector swapped for an ERC-20 transfer", of: "erc20_approve", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = "0xa9059cbb" + s.dataHex.slice(10)) },
  { name: "revoke of an unlisted spender given a venue", of: "erc20_approve revoke of an unlisted spender", errorCode: "invalid_call_view", mutate: (s) => void (s.view.venue = "Aave v3") },
  { name: "weth_deposit value raised", of: "weth_deposit", errorCode: "payload_view_mismatch", mutate: (s) => void (s.valueHex = "0xde0b6b3a7640000") },
  { name: "weth_deposit value removed", of: "weth_deposit", errorCode: "calldata_not_canonical", mutate: (s) => void (s.valueHex = "0x0") },
  { name: "weth_deposit with trailing calldata", of: "weth_deposit", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex += "00".repeat(32)) },
  { name: "weth_deposit sent to another contract", of: "weth_deposit", errorCode: "calldata_not_canonical", mutate: (s) => void (s.to = ADDR_SECOND_CHECKSUM) },
  {
    name: "WETH given the Rocket Pool role, so deposit() would decode as another kind",
    of: "weth_deposit",
    errorCode: "role_not_pinned",
    mutate: (s) => void (s.roles[WETH] = "rocket_deposit_pool"),
  },
  {
    name: "role table naming a contract the page does not pin",
    of: "aave_supply",
    errorCode: "role_not_pinned",
    mutate: (s) => void (s.roles[ADDR_SECOND_CHECKSUM] = "aave_pool"),
  },
  {
    name: "role table naming the Sepolia WETH on Anvil",
    of: "weth_deposit",
    errorCode: "role_not_pinned",
    mutate: (s) => void (s.roles["0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"] = "weth"),
  },
  { name: "weth_withdraw carrying value", of: "weth_withdraw", errorCode: "calldata_not_canonical", mutate: (s) => void (s.valueHex = "0x1") },
  { name: "swap minimum output lowered to 1 in the calldata", of: "uniswap_v3_exact_in", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 5, 1n)) },
  { name: "swap minimum output lowered to 0 in the calldata", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 5, 0n)) },
  { name: "swap input amount raised in the calldata", of: "uniswap_v3_exact_in", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 4, 900_000_000n)) },
  { name: "swap output token replaced in the calldata", of: "uniswap_v3_exact_in", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 1, DAI)) },
  { name: "swap fee tier changed in the calldata", of: "uniswap_v3_exact_in", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 2, 10_000n)) },
  { name: "swap fee wider than uint24", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 2, (1n << 24n) + 500n)) },
  { name: "swap deadline pushed out in the calldata", of: "uniswap_v3_exact_in", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 0, SWAP_DEADLINE + 86_400n)) },
  { name: "swap price limit set", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withInnerWord(s.dataHex, 6, 1n)) },
  { name: "multicall holding two calls", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 2, 2n)) },
  { name: "multicall element at offset 0x40", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 3, 0x40n)) },
  { name: "multicall with dirty padding", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = s.dataHex.slice(0, -2) + "01") },
  { name: "swap router replaced", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.to = ADDR_SECOND_CHECKSUM) },
  { name: "swap carrying value", of: "uniswap_v3_exact_in", errorCode: "calldata_not_canonical", mutate: (s) => void (s.valueHex = "0x1") },
  {
    name: "exact-output inner selector swapped for exact-input",
    of: "uniswap_v3_exact_out",
    errorCode: "payload_view_mismatch",
    mutate: (s) => void (s.dataHex = s.dataHex.slice(0, INNER_WORDS_AT - 8) + "04e45aaf" + s.dataHex.slice(INNER_WORDS_AT)),
  },
  { name: "V2 path ending at a token that is not WETH", of: "uniswap_v2_tokens_for_eth", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 7, DAI)) },
  { name: "V2 path of three tokens", of: "uniswap_v2_eth_for_tokens", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 4, 3n)) },
  { name: "V2 sale without its WETH role", of: "uniswap_v2_tokens_for_eth", errorCode: "calldata_not_canonical", mutate: (s) => void delete s.roles[WETH] },
  { name: "V2 purchase value raised", of: "uniswap_v2_eth_for_tokens", errorCode: "payload_view_mismatch", mutate: (s) => void (s.valueHex = "0xde0b6b3a7640000") },
  { name: "aave_supply amount raised in the calldata", of: "aave_supply", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 1, 5_000_000_000n)) },
  { name: "aave_supply asset replaced in the calldata", of: "aave_supply", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 0, DAI)) },
  { name: "aave_supply address word with dirty padding", of: "aave_supply", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = s.dataHex.slice(0, 10) + "01" + s.dataHex.slice(12)) },
  { name: "aave_supply referral code set", of: "aave_supply", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 3, 7n)) },
  { name: "aave_supply calldata truncated by one byte", of: "aave_supply", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = s.dataHex.slice(0, -2)) },
  { name: "aave_supply calldata extended by one word", of: "aave_supply", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex += abiWord(0n)) },
  { name: "aave_withdraw amount swapped for the max sentinel", of: "aave_withdraw", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 1, UINT256_MAX)) },
  { name: "aave_borrow at the stable rate", of: "aave_borrow", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 2, 1n)) },
  { name: "aave_repay max swapped for an amount", of: "aave_repay max", errorCode: "payload_view_mismatch", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 1, 5n)) },
  { name: "Lido referral set", of: "lido_submit", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex = withWord(s.dataHex, 0, ADDR_SECOND_CHECKSUM)) },
  { name: "stake and wrap sent to stETH", of: "lido_stake_wrap", errorCode: "calldata_not_canonical", mutate: (s) => void (s.to = STETH) },
  { name: "wrap without the stETH role", of: "wsteth_wrap", errorCode: "calldata_not_canonical", mutate: (s) => void delete s.roles[STETH] },
  { name: "deposit pool deposit carrying calldata", of: "rocketpool_deposit", errorCode: "calldata_not_canonical", mutate: (s) => void (s.dataHex += abiWord(1n)) },
  { name: "view amount lowered while the calldata is unchanged", of: "erc20_approve", errorCode: "payload_view_mismatch", mutate: (s) => void (s.view.amount = "1") },
  { name: "view names another kind with the same layout", of: "aave_supply", errorCode: "payload_view_mismatch", mutate: (s) => void (s.view.kind = "aave_repay") },
  { name: "view carries a field the kind does not have", of: "erc20_approve", errorCode: "payload_view_mismatch", mutate: (s) => void (s.view.recipient = ADDR_SECOND_CHECKSUM) },
  { name: "view amount in a non-canonical form", of: "aave_supply", errorCode: "payload_view_mismatch", mutate: (s) => void (s.view.amount = "0500000000") },
  { name: "view without its token symbol", of: "aave_supply", errorCode: "invalid_call_view", mutate: (s) => void (s.view.token!.symbol = "") },
  { name: "view with decimals that are not a small integer", of: "aave_supply", errorCode: "invalid_call_view", mutate: (s) => void (s.view.token!.decimals = 6.5) },
  { name: "view without its venue label", of: "uniswap_v3_exact_in", errorCode: "invalid_call_view", mutate: (s) => void delete s.view.venue },
  { name: "venue label bound to another contract", of: "uniswap_v3_exact_in", errorCode: "invalid_call_view", mutate: (s) => void (s.view.venueContract = AAVE_POOL) },
  { name: "venue label bound to no contract", of: "aave_supply", errorCode: "invalid_call_view", mutate: (s) => void delete s.view.venueContract },
  { name: "approve venue bound to the token instead of the spender", of: "erc20_approve", errorCode: "invalid_call_view", mutate: (s) => void (s.view.venueContract = USDC) },
  { name: "venue on a staking call", of: "lido_submit", errorCode: "invalid_call_view", mutate: (s) => void (s.view.venue = "Lido") },
  { name: "token symbol with a zero-width space", of: "aave_supply", errorCode: "invalid_call_view", mutate: (s) => void (s.view.token!.symbol = "US​DC") },
  { name: "token symbol ETH for an ERC-20", of: "aave_borrow", errorCode: "invalid_call_view", mutate: (s) => void (s.view.token!.symbol = "ETH") },
  { name: "venue label with a trailing space", of: "aave_repay", errorCode: "invalid_call_view", mutate: (s) => void (s.view.venue = "Aave v3 ") },
  {
    name: "approval of 2^128 in calldata and view",
    of: "erc20_approve",
    errorCode: "calldata_not_canonical",
    mutate: (s) => {
      s.dataHex = withWord(s.dataHex, 1, 1n << 128n);
      s.view.amount = (1n << 128n).toString();
    },
  },
  { name: "view decimals that differ from the token table", of: "aave_supply", errorCode: "token_decimals_mismatch", mutate: (s) => void (s.view.token!.decimals = 18) },
  { name: "token table decimals that differ from the view", of: "uniswap_v3_exact_in", errorCode: "token_decimals_mismatch", mutate: (s) => void (s.tokens[WETH] = 6) },
  { name: "token table without a token of the call", of: "uniswap_v3_exact_out", errorCode: "token_decimals_mismatch", mutate: (s) => void delete s.tokens[USDC] },
  { name: "token table with an extra token", of: "aave_borrow", errorCode: "token_decimals_mismatch", mutate: (s) => void (s.tokens[DAI] = 18) },
  { name: "wrapped target with 17 decimals", of: "weth_withdraw", errorCode: "token_decimals_mismatch", mutate: (s) => void (s.tokens[WETH] = 17) },
  { name: "role table naming an unknown role", of: "aave_supply", errorCode: "invalid_session_payload", mutate: (s) => void (s.roles[AAVE_POOL] = "bridge") },
  { name: "token table with a lowercase duplicate", of: "aave_supply", errorCode: "invalid_session_payload", mutate: (s) => void (s.tokens[USDC.toLowerCase()] = 6) },
  { name: "gas hint of zero", of: "aave_supply", errorCode: "invalid_gas_hint", mutate: (s) => void (s.gasHex = "0x0") },
  { name: "gas hint above 2^24", of: "aave_supply", errorCode: "invalid_gas_hint", mutate: (s) => void (s.gasHex = "0x1000001") },
  { name: "no gas hint", of: "aave_supply", errorCode: "invalid_gas_hint", mutate: (s) => void delete (s as Partial<SessionSignCall>).gasHex },
];

for (const tamper of SESSION_TAMPERS) {
  test(`sign_call refuses a session tampered after Go's check: ${tamper.name}`, async ({ page }) => {
    await openTamperedSignCall(page, tamper.of, tamper.mutate);
    await expectSignCallRefused(page, tamper.errorCode);
  });
}

// The calldata and the view agree with each other here. Only the account that
// receives the proceeds is not the connected sender.
const FOREIGN_PROCEEDS: { of: string; word: number; field: "recipient" | "onBehalfOf" }[] = [
  { of: "aave_supply", word: 2, field: "onBehalfOf" },
  { of: "aave_withdraw", word: 2, field: "recipient" },
  { of: "aave_borrow", word: 4, field: "onBehalfOf" },
  { of: "aave_repay", word: 3, field: "onBehalfOf" },
];

for (const foreign of FOREIGN_PROCEEDS) {
  test(`sign_call refuses ${foreign.of} whose ${foreign.field} is not the connected account`, async ({ page }) => {
    await openTamperedSignCall(page, foreign.of, (s) => {
      s.dataHex = withWord(s.dataHex, foreign.word, ADDR_SECOND_CHECKSUM);
      s.view[foreign.field] = ADDR_SECOND_CHECKSUM;
    });
    await expectSignCallRefused(page, "proceeds_not_sender");
  });
}

test("sign_call refuses a V2 sale whose recipient is not the connected account", async ({ page }) => {
  await openTamperedSignCall(page, "uniswap_v2_tokens_for_eth", (s) => {
    s.dataHex = withWord(s.dataHex, 3, ADDR_SECOND_CHECKSUM);
    s.view.recipient = ADDR_SECOND_CHECKSUM;
  });
  await expectSignCallRefused(page, "calldata_not_canonical");
});

test("sign_call refuses hostile token symbols and venue labels, and renders nothing from them", async ({ page }) => {
  const hostileSymbol = `<img src=x onerror="window.__xss=1">`;
  const hostileVenue = `<script>window.__xss=2</script><b>Uni</b>`;
  await openTamperedSignCall(page, "erc20_approve", (s) => {
    s.view.token!.symbol = hostileSymbol;
    s.view.venue = hostileVenue;
  });
  await expectSignCallRefused(page, "invalid_call_view");

  const domAudit = await page.evaluate(() => ({
    xss: (window as unknown as Record<string, unknown>).__xss ?? null,
    imgs: document.querySelectorAll("img").length,
    bolds: document.querySelectorAll("b").length,
    scripts: document.querySelectorAll("script").length,
    summaryText: document.getElementById("call-summary")?.textContent,
  }));
  expect(domAudit).toEqual({ xss: null, imgs: 0, bolds: 0, scripts: 1, summaryText: "" });
});

test("sign_call refuses display metadata with bidi or control characters instead of cleaning it", async ({ page }) => {
  const mutations: ((s: SessionSignCall) => void)[] = [
    (s) => void (s.view.token!.symbol = "‮USDC‏\n"),
    (s) => void (s.view.venue = "Aave⁦ v3⁩"),
  ];
  for (const mutate of mutations) {
    await harness.send({ cmd: "reset" });
    const tab = await page.context().newPage();
    await openTamperedSignCall(tab, "aave_supply", mutate);
    await expectSignCallRefused(tab, "invalid_call_view");
    await tab.close();
  }
});

test("sign_call RNS-25 guard blocks eth_sendTransaction for another account or chain", async ({ context }) => {
  for (const wrong of [
    { wallet: anvilWallet({ accounts: [ADDR_SECOND_LOWER] }), methods: ["eth_accounts"], errorCode: "signer_mismatch" },
    {
      // The page asks the wallet to switch to the approved chain (DA-14); a wallet that stays
      // on another chain must still never be asked to sign.
      wallet: anvilWallet({ chainIdHex: SEPOLIA_CHAIN_HEX, switchBehavior: "no_switch" }),
      methods: ["eth_accounts", "eth_chainId", "wallet_switchEthereumChain", "eth_chainId"],
      errorCode: "chain_mismatch",
    },
  ]) {
    await harness.send({ cmd: "reset" });
    const page = await context.newPage();
    await installMockEIP6963Providers(page, [wrong.wallet]);
    const op = await startSignCall(signCallCase("uniswap_v3_exact_in"));
    expect(op.ok, op.error).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#status-text")).toHaveClass(/error/);

    const calls = await assertOnlyAllowedTypedRPCMethods(page);
    expect(calls.map((call) => call.method)).toEqual(wrong.methods);
    const st = await harness.send({ cmd: "state" });
    expect(st.results?.[0]).toMatchObject({ kind: "sign_call", status: "error", errorCode: wrong.errorCode });
    await page.close();
  }
});

test("sign_call rejected in the wallet reports rejected and no transaction hash", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ sendTxReject: true })]);
  const op = await startSignCall(signCallCase("aave_supply"));
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction rejected in wallet.");
  await expect(page.locator("#call-summary")).toHaveText("Supply 500 USDC to Aave v3 for your own account");
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]).toMatchObject({ kind: "sign_call", status: "rejected", errorCode: "4001" });
  expect(st.results?.[0]?.txHash).toBeUndefined();
});

test("Go refuses a transfer, a mismatched view, foreign proceeds and unpinned contracts before any page opens", async () => {
  const approve = signCallCase("erc20_approve");
  const swap = signCallCase("uniswap_v3_exact_in");
  const supply = signCallCase("aave_supply");
  const deposit = signCallCase("weth_deposit");
  for (const refused of [
    { ...approve, data: "0xa9059cbb" + approve.data.slice(10) },
    { ...approve, view: { ...approve.view, amount: "100000001" } },
    signCallCases(ADDR_SECOND_CHECKSUM).find((c) => c.name === "aave_supply")!,
    signCallCases(ADDR_SECOND_CHECKSUM).find((c) => c.name === "uniswap_v3_exact_in")!,
    // Metadata that is not the registry's.
    { ...approve, view: { ...approve.view, token: { address: USDC, symbol: "USDC", decimals: 18 } } },
    { ...signCallCase("erc20_approve revoke"), view: { ...signCallCase("erc20_approve revoke").view, venue: "your own account" } },
    { ...deposit, to: ADDR_SECOND_CHECKSUM, view: { ...deposit.view, target: ADDR_SECOND_CHECKSUM } },
    // A spender, a fee tier and a reserve that the registries do not list.
    {
      ...approve,
      data: calldata("095ea7b3", ADDR_SECOND_CHECKSUM, 100_000_000n),
      view: { ...approve.view, spender: ADDR_SECOND_CHECKSUM, venue: undefined, venueContract: undefined },
    },
    { ...swap, data: withInnerWord(swap.data, 2, 2500n), view: { ...swap.view, fee: 2500 } },
    {
      ...supply,
      data: withWord(supply.data, 0, ADDR_SECOND_CHECKSUM),
      view: { ...supply.view, token: { address: ADDR_SECOND_CHECKSUM, symbol: "USDC", decimals: 6 } },
    },
    // A swap whose deadline is before the bridge clock.
    { ...swap, data: withWord(swap.data, 0, 1790000600n), view: { ...swap.view, deadline: "1790000600" } },
  ]) {
    const op = await startSignCall(refused);
    expect(op.ok, JSON.stringify(refused.view)).toBe(false);
    expect(op.error).toContain("invalid sign call request");
    expect(op.url).toBeUndefined();
  }
  const st = await harness.send({ cmd: "state" });
  expect(st.activeOperation).toBeUndefined();
  expect(st.results ?? []).toHaveLength(0);
});

test("sign_call shows the decoded call before a wallet is chosen or asked", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    anvilWallet({ uuid: "wallet-1", name: "Alpha Wallet", rdns: "io.alpha.wallet" }),
    anvilWallet({ uuid: "wallet-2", name: "Beta Wallet", rdns: "io.beta.wallet" }),
  ]);
  await page.clock.setFixedTime(PAGE_NOW);
  const c = signCallCase("uniswap_v3_exact_in");
  const op = await startSignCall(c);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);

  await expect(page.locator("#provider-list button")).toHaveCount(2);
  await expect(page.locator("#call-summary")).toHaveText(c.summary);
  await expect(page.locator("#call-target")).toHaveText(`Contract: ${SWAP_ROUTER}`);
  expect(await assertOnlyAllowedTypedRPCMethods(page)).toEqual([]);

  await page.locator("#provider-list button").nth(1).click();
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((call) => `${call.provider}:${call.method}`)).toEqual([
    "wallet-2:eth_accounts",
    "wallet-2:eth_chainId",
    "wallet-2:eth_sendTransaction",
  ]);
});

test("The decoded-call card stays hidden for operations that are not a contract call", async ({ page }) => {
  await installMockEIP6963Providers(page, [sepoliaWallet()]);
  const op = await harness.send({
    cmd: "start_sign_erc20",
    from: ADDR_PRIMARY_CHECKSUM,
    to: RECIPIENT_CHECKSUM,
    token: TOKEN_USDC,
    chainId: SEPOLIA_CHAIN_ID,
  });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#call-card")).toBeHidden();
  await expect(page.locator("#call-summary")).toHaveText("");
});

test("Go labels the page from the pinned registries when the request carries no metadata", async ({ page }) => {
  const approve = signCallCase("erc20_approve");
  const bare: CallView = { ...approve.view, venue: undefined, venueContract: undefined, token: { address: USDC } as TokenView };
  await installMockEIP6963Providers(page, [anvilWallet()]);
  const op = await startSignCall({ ...approve, view: bare });
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction submitted.");
  await expect(page.locator("#call-summary")).toHaveText(approve.summary);
});

// The page's decoder must accept exactly what Go's accepts, field for field. The harness
// builds every vector from the canonical calls and records Go's verdict.
test("The page decoder agrees with Go's decoder on every bound it checks", async () => {
  const res = await harness.send({ cmd: "defi_vectors", from: ADDR_PRIMARY_CHECKSUM });
  expect(res.ok, res.error).toBe(true);
  const vectors = res.vectors ?? [];
  const want: Record<DefiVector["go"], string> = {
    ok: "ok",
    malformed: "calldata_not_canonical",
    foreign_proceeds: "proceeds_not_sender",
    unlabeled: "invalid_call_view",
  };
  const fallbackView = signCallCase("aave_supply").view;
  const seen: Record<string, number> = {};
  const disagreements: string[] = [];
  for (const v of vectors) {
    const got = prepareSignCall(
      {
        from: ADDR_PRIMARY_CHECKSUM,
        to: v.to,
        valueHex: v.valueHex,
        dataHex: v.dataHex,
        gasHex: GAS_HEX,
        view: v.view ?? fallbackView,
        roles: v.roles,
        tokens: v.tokens,
      },
      PAGE_NOW,
      ANVIL_CHAIN_ID
    );
    const verdict = got.ok ? "ok" : got.errorCode;
    seen[v.go] = (seen[v.go] ?? 0) + 1;
    if (verdict !== want[v.go]) {
      disagreements.push(`${v.name}: Go ${v.go}, page ${verdict}`);
    }
  }
  console.log(`decoder parity: ${vectors.length} vectors, ${JSON.stringify(seen)}, ${disagreements.length} disagreements`);
  expect(disagreements.slice(0, 20)).toEqual([]);
  // Each verdict occurs, so the comparison covers acceptance and every refusal.
  for (const verdict of Object.keys(want)) {
    expect(seen[verdict] ?? 0, verdict).toBeGreaterThan(10);
  }
});

// The page's Morpho decoder (web/src/morpho.ts) must accept exactly the Morpho calls and
// batches Go's bridge accepts. A single call is a sign_tx, which never takes a Morpho
// approval; a batch is every call plus the batch shape.
test("The page's Morpho decoder agrees with Go on every call and batch vector", async () => {
  const res = await harness.send({ cmd: "morpho_vectors", from: ADDR_PRIMARY_CHECKSUM });
  expect(res.ok, res.error).toBe(true);
  const vectors = res.morphoVectors ?? [];
  const owner = ADDR_PRIMARY_CHECKSUM.toLowerCase();
  const disagreements: string[] = [];
  let accepted = 0;
  for (const v of vectors) {
    const calls = v.calls;
    const each = calls.every((c) => c.summary.kind === "weth_wrap" || verifyMorpho(c, owner, 11155111));
    const single = calls[0]?.summary.kind;
    const page = calls.length === 1 ? each && single !== "morpho_approve" && single !== "morpho_approve_vault" : each && verifyMorphoBatch(calls);
    if (page) accepted++;
    if (page !== v.go) disagreements.push(`${v.name}: Go ${String(v.go)}, page ${String(page)}`);
  }
  console.log(`morpho parity: ${vectors.length} vectors, ${accepted} accepted, ${disagreements.length} disagreements`);
  expect(disagreements.slice(0, 20)).toEqual([]);
  expect(vectors.length).toBeGreaterThan(1000);
  expect(accepted).toBeGreaterThan(20);
});

test("sign_call shows a swap deadline as a time, and says when it has passed", async ({ context }) => {
  const swap = signCallCase("uniswap_v3_exact_in");
  const far = (1n << 64n) - 1n;
  for (const shown of [
    { pageNow: Date.parse("2026-11-22T12:59:30Z"), c: swap, detail: "Expires 2026-11-22 13:00:00 UTC, in 30 seconds." },
    { pageNow: Date.parse("2026-11-20T12:00:00Z"), c: swap, detail: "Expires 2026-11-22 13:00:00 UTC, in 2 days." },
    {
      pageNow: Date.parse("2026-11-22T13:00:00Z"),
      c: swap,
      detail: "Expires 2026-11-22 13:00:00 UTC, which has already passed, so the swap will fail.",
    },
    {
      pageNow: PAGE_NOW,
      c: { ...swap, data: withWord(swap.data, 0, far), view: { ...swap.view, deadline: far.toString() } },
      detail: "Expires after the year 9999.",
    },
  ]) {
    await harness.send({ cmd: "reset" });
    const page = await context.newPage();
    await installMockEIP6963Providers(page, [anvilWallet()]);
    await page.clock.setFixedTime(shown.pageNow);
    const op = await startSignCall(shown.c);
    expect(op.ok, op.error).toBe(true);
    await page.goto(op.url!);
    await expect(page.locator("#call-detail")).toHaveText(`Proceeds go to your own account. ${shown.detail}`);
    await page.close();
  }
});

test("sign_call names the chain in eth_sendTransaction, so a wallet that moved after the guard refuses", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ chainAfterGuard: "0x1" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const op = await startSignCall(signCallCase("aave_supply"));
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Transaction signing failed.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((call) => call.method)).toEqual(["eth_accounts", "eth_chainId", "eth_sendTransaction"]);
  expect((calls[2]?.params?.[0] as { chainId?: string }).chainId).toBe(ANVIL_CHAIN_HEX);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]).toMatchObject({ kind: "sign_call", status: "error", errorCode: "-32602" });
  expect(st.results?.[0]?.txHash).toBeUndefined();
});

test("The matching-code card stays hidden until the page has read its session", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet()]);
  let release: () => void = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route("**/session", async (route) => {
    await held;
    await route.continue();
  });
  const op = await harness.send({ cmd: "start_connect" });
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Initializing session...");
  await expect(page.locator("#code-card")).toBeHidden();
  release();
  await expect(page.locator("#code-card")).toBeVisible();
  await expect(page.locator("#matching-code")).toHaveText(op.matchingCode!);
});

// KindSendCalls: 2 to 10 typed calls sent through one atomic wallet_sendCalls, under the
// approval rule. The approve case approves exactly the 100 USDC the exact-input swap spends.

const SEQUENTIAL_FALLBACK =
  "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done.";
const CALLS_REFUSED = "Contract calls did not match the reviewed plan steps.";

function startSendCalls(cases: SignCallCase[]): Promise<HarnessResponse> {
  return harness.send({
    cmd: "start_send_calls",
    from: ADDR_PRIMARY_CHECKSUM,
    chainId: ANVIL_CHAIN_ID,
    calls: cases.map((c) => ({ to: c.to, valueWei: c.valueWei.toString(), dataHex: c.data, view: c.view })),
  });
}

function approveThenSwap(): SignCallCase[] {
  return [signCallCase("erc20_approve"), signCallCase("uniswap_v3_exact_in")];
}

async function openTamperedSendCalls(page: Page, mutate: (s: SessionSendCalls) => void): Promise<void> {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { sendCalls: SessionSendCalls };
    mutate(body.sendCalls);
    await route.fulfill({ response, json: body });
  });
  const op = await startSendCalls(approveThenSwap());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
}

async function expectSendCallsRefused(page: Page, errorCode: string): Promise<void> {
  await expect(page.locator("#status-text")).toHaveText(CALLS_REFUSED);
  await expect(page.locator("#detail-text")).toHaveText("No wallet signature was requested.");
  await expect(page.locator("#call-card")).toBeHidden();
  expect(await assertOnlyAllowedTypedRPCMethods(page)).toEqual([]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "send_calls", status: "error", errorCode });
}

test("send_calls sends an exact approval pair through one atomic wallet_sendCalls", async ({ page }) => {
  const batchHash = "0x" + "ab".repeat(32);
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready", batchCallId: "0xpair", batchTxHash: batchHash })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const [approve, swap] = approveThenSwap();
  const op = await startSendCalls([approve!, swap!]);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");

  await expect(page.locator("#op-meta")).toHaveText("Requested action: Sign 2 contract calls together on Anvil");
  await expect(page.locator("#call-summary")).toHaveText("Send 2 contract calls together. All of them go through, or none does.");
  await expect(page.locator("#call-detail")).toHaveText(`1. ${approve!.summary}\n2. ${swap!.summary}`);
  await expect(page.locator("#call-tokens")).toHaveText(`Tokens: USDC ${USDC}, WETH ${WETH}`);
  await expect(page.locator("#call-target")).toHaveText(`Contracts: ${USDC}, ${SWAP_ROUTER}`);

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual([
    "eth_accounts",
    "eth_chainId",
    "wallet_getCapabilities",
    "wallet_sendCalls",
    "wallet_getCallsStatus",
    "wallet_getCallsStatus",
  ]);
  expect(calls[3]?.params).toEqual([
    {
      version: "2.0.0",
      chainId: ANVIL_CHAIN_HEX,
      from: ADDR_PRIMARY_CHECKSUM,
      atomicRequired: true,
      calls: [
        { to: USDC, value: "0x0", data: approve!.data },
        { to: SWAP_ROUTER, value: "0x0", data: swap!.data },
      ],
    },
  ]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "send_calls", status: "ok", batchCallId: "0xpair", txHash: batchHash });
});

test("send_calls reports atomic_unsupported", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "unsupported" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const op = await startSendCalls(approveThenSwap());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText(SEQUENTIAL_FALLBACK);

  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "wallet_getCapabilities"]);
  expect(calls.some((c) => c.method === "wallet_sendCalls")).toBe(false);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "send_calls", status: "atomic_unsupported" });
  expect(st.results?.[0]?.txHash).toBeUndefined();
});

// Once wallet_sendCalls returned a batch ID, the wallet may send the batch, so neither a
// 4001 from a status poll nor the end of the polls may say that nothing was sent.
test("send_calls whose status poll answers 4001 says the status is unknown", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready", batchStatus: "reject_4001" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const op = await startSendCalls(approveThenSwap());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("The wallet took the batch, but its status is unknown.");
  await expect(page.locator("#detail-text")).toHaveText("Check the wallet's activity before you try again.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["eth_accounts", "eth_chainId", "wallet_getCapabilities", "wallet_sendCalls", "wallet_getCallsStatus"]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results).toHaveLength(1);
  expect(st.results?.[0]).toMatchObject({ kind: "send_calls", status: "error", errorCode: "batch_status_unknown" });
});

test("send_calls still pending after the last status poll says the status is unknown", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready", batchStatus: "pending" })]);
  await page.clock.install({ time: PAGE_NOW });
  const op = await startSendCalls(approveThenSwap());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  const status = page.locator("#status-text");
  await expect(status).toHaveText("Discovering browser wallets (EIP-6963)...");
  await page.clock.runFor(300);
  await expect(status).toHaveText("Waiting for batch transaction hash...");
  await page.clock.runFor(61_000);
  await expect(status).toHaveText("The wallet took the batch, but its status is unknown.");
  await expect(page.locator("#detail-text")).toHaveText("Check the wallet's activity before you try again.");
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  expect(calls.filter((c) => c.method === "wallet_getCallsStatus")).toHaveLength(60);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]).toMatchObject({ kind: "send_calls", status: "error", errorCode: "batch_timeout" });
});

test("send_calls refuses a lone approval", async ({ page }) => {
  // The swap after the approval becomes a WETH deposit, which spends no allowance. The
  // deposit itself is a valid call, and the token table still fits.
  const deposit = signCallCase("weth_deposit");
  await openTamperedSendCalls(page, (s) => {
    s.calls[1] = { to: deposit.to, valueHex: "0x" + deposit.valueWei.toString(16), dataHex: deposit.data, view: deposit.view };
  });
  await expectSendCallsRefused(page, "approval_not_paired");
});

test("send_calls refuses a spend smaller than its approval", async ({ page }) => {
  await openTamperedSendCalls(page, (s) => {
    s.calls[1]!.dataHex = withInnerWord(s.calls[1]!.dataHex, 4, 99_999_999n);
    s.calls[1]!.view.amountIn = "99999999";
  });
  await expectSendCallsRefused(page, "approval_not_paired");
});

const FORGED_BATCHES: { name: string; errorCode: string; mutate: (s: SessionSendCalls) => void }[] = [
  {
    name: "a spend larger than its approval",
    errorCode: "approval_not_paired",
    mutate: (s) => {
      s.calls[1]!.dataHex = withInnerWord(s.calls[1]!.dataHex, 4, 100_000_001n);
      s.calls[1]!.view.amountIn = "100000001";
    },
  },
  {
    name: "a revoke inside the batch",
    errorCode: "approval_not_paired",
    mutate: (s) => {
      s.calls[0]!.dataHex = withWord(s.calls[0]!.dataHex, 1, 0n);
      s.calls[0]!.view.amount = "0";
    },
  },
  {
    name: "an approval of another spender",
    errorCode: "approval_not_paired",
    mutate: (s) => {
      s.calls[0]!.dataHex = withWord(s.calls[0]!.dataHex, 0, AAVE_POOL);
      s.calls[0]!.view.spender = AAVE_POOL;
      s.calls[0]!.view.venue = "Aave v3";
      s.calls[0]!.view.venueContract = AAVE_POOL;
    },
  },
  {
    // The approval names DAI and the swap spends USDC, with the same spender and amount.
    name: "an approval of another token than the spend",
    errorCode: "approval_not_paired",
    mutate: (s) => {
      s.calls[0]!.to = DAI;
      s.calls[0]!.view.target = DAI;
      s.calls[0]!.view.token = { address: DAI, symbol: "DAI", decimals: 18 };
      s.tokens[DAI] = 18;
    },
  },
  { name: "two approvals before the spend", errorCode: "approval_not_paired", mutate: (s) => void s.calls.unshift({ ...s.calls[0]! }) },
  { name: "the approval after its spend", errorCode: "approval_not_paired", mutate: (s) => void s.calls.reverse() },
  { name: "a single call", errorCode: "invalid_session_payload", mutate: (s) => void s.calls.pop() },
  { name: "a call that does not decode", errorCode: "calldata_not_canonical", mutate: (s) => void (s.calls[1]!.dataHex += "00") },
  { name: "a swap paying another account", errorCode: "calldata_not_canonical", mutate: (s) => {
      s.calls[1]!.dataHex = withInnerWord(s.calls[1]!.dataHex, 3, ADDR_SECOND_CHECKSUM);
      s.calls[1]!.view.recipient = ADDR_SECOND_CHECKSUM;
    },
  },
  { name: "a token table without WETH", errorCode: "token_decimals_mismatch", mutate: (s) => void delete s.tokens[WETH] },
  { name: "a router role on a contract the page does not pin", errorCode: "role_not_pinned", mutate: (s) => void (s.roles[ADDR_SECOND_CHECKSUM] = "uniswap_v3_router") },
  { name: "a view naming another kind", errorCode: "payload_view_mismatch", mutate: (s) => void (s.calls[1]!.view.kind = "uniswap_v3_exact_out") },
];

for (const forged of FORGED_BATCHES) {
  test(`send_calls refuses a batch with ${forged.name}`, async ({ page }) => {
    await openTamperedSendCalls(page, forged.mutate);
    await expectSendCallsRefused(page, forged.errorCode);
  });
}

test("Go refuses a batch that breaks the approval rule before any page opens", async () => {
  const [approve, swap] = approveThenSwap();
  const larger = { ...approve!, data: withWord(approve!.data, 1, 100_000_001n), view: { ...approve!.view, amount: "100000001" } };
  const revoke = { ...approve!, data: withWord(approve!.data, 1, 0n), view: { ...approve!.view, amount: "0" } };
  for (const refused of [[larger, swap!], [revoke, swap!], [swap!, approve!], [approve!, signCallCase("weth_deposit")]]) {
    const op = await startSendCalls(refused);
    expect(op.ok).toBe(false);
    expect(op.error).toContain("invalid send calls request");
    expect(op.url).toBeUndefined();
  }
  const st = await harness.send({ cmd: "state" });
  expect(st.activeOperation).toBeUndefined();
});

// An exact-output swap can take less than its MaxIn, so its pair ends with a revoke of the
// rest: approve 170 USDC, swap at most 170 USDC, revoke the router.
function exactOutputTriple(): SignCallCase[] {
  const approve = signCallCase("erc20_approve");
  const usdc = approve.view.token!;
  return [
    {
      ...approve,
      data: withWord(approve.data, 1, 170_000_000n),
      view: { ...approve.view, amount: "170000000" },
      summary: "Approve Uniswap v3 to spend exactly 170 USDC",
    },
    signCallCase("uniswap_v3_exact_out"),
    {
      ...approve,
      data: calldata("095ea7b3", SWAP_ROUTER, 0n),
      view: { kind: "erc20_approve", target: USDC, venue: "Uniswap v3", venueContract: SWAP_ROUTER, token: usdc, spender: SWAP_ROUTER, amount: "0" },
      summary: "Revoke Uniswap v3's permission to spend USDC",
    },
  ];
}

async function openTamperedExactOutput(page: Page, mutate: (s: SessionSendCalls) => void): Promise<void> {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { sendCalls: SessionSendCalls };
    mutate(body.sendCalls);
    await route.fulfill({ response, json: body });
  });
  const op = await startSendCalls(exactOutputTriple());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
}

test("send_calls sends an exact-output pair followed by the revoke of its allowance", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const triple = exactOutputTriple();
  const op = await startSendCalls(triple);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");
  await expect(page.locator("#call-detail")).toHaveText(triple.map((c, i) => `${String(i + 1)}. ${c.summary}`).join("\n"));
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const sent = (calls.find((c) => c.method === "wallet_sendCalls")?.params?.[0] as { calls: { data: string }[] }).calls;
  expect(sent.map((c) => c.data)).toEqual(triple.map((c) => c.data));
});

test("send_calls refuses an exact-output pair without the revoke of its allowance", async ({ page }) => {
  await openTamperedExactOutput(page, (s) => void s.calls.pop());
  await expectSendCallsRefused(page, "approval_not_paired");
});

test("send_calls refuses an exact-output pair that revokes another token", async ({ page }) => {
  await openTamperedExactOutput(page, (s) => {
    s.calls[2]!.to = WETH;
    s.calls[2]!.view.target = WETH;
    s.calls[2]!.view.token = { address: WETH, symbol: "WETH", decimals: 18 };
  });
  await expectSendCallsRefused(page, "approval_not_paired");
});

test("send_calls refuses an exact-output pair that revokes another spender", async ({ page }) => {
  await openTamperedExactOutput(page, (s) => {
    s.calls[2]!.dataHex = withWord(s.calls[2]!.dataHex, 0, AAVE_POOL);
    s.calls[2]!.view.spender = AAVE_POOL;
    s.calls[2]!.view.venue = "Aave v3";
    s.calls[2]!.view.venueContract = AAVE_POOL;
  });
  await expectSendCallsRefused(page, "approval_not_paired");
});

// An Aave repay takes the smaller of its amount and the debt, so its pair also ends with a
// revoke of the rest: approve the pool for the repay amount of WETH, repay, revoke the pool.
function repayTriple(): SignCallCase[] {
  const repay = signCallCase("aave_repay");
  const weth = repay.view.token!;
  return [
    {
      name: "erc20_approve for a repay",
      to: WETH,
      valueWei: 0n,
      data: calldata("095ea7b3", AAVE_POOL, 10_000_000_000_000_001n),
      view: { kind: "erc20_approve", target: WETH, venue: "Aave v3", venueContract: AAVE_POOL, token: weth, spender: AAVE_POOL, amount: "10000000000000001" },
      summary: "Approve Aave v3 to spend exactly 0.010000000000000001 WETH",
      tokens: `Token: WETH ${WETH}`,
    },
    repay,
    {
      name: "erc20_approve revoke after a repay",
      to: WETH,
      valueWei: 0n,
      data: calldata("095ea7b3", AAVE_POOL, 0n),
      view: { kind: "erc20_approve", target: WETH, venue: "Aave v3", venueContract: AAVE_POOL, token: weth, spender: AAVE_POOL, amount: "0" },
      summary: "Revoke Aave v3's permission to spend WETH",
      tokens: `Token: WETH ${WETH}`,
    },
  ];
}

test("send_calls sends an Aave repay pair followed by the revoke of its allowance", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  const triple = repayTriple();
  const op = await startSendCalls(triple);
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Atomic batch submitted.");
  await expect(page.locator("#call-detail")).toHaveText(triple.map((c, i) => `${String(i + 1)}. ${c.summary}`).join("\n"));
  const calls = await assertOnlyAllowedTypedRPCMethods(page);
  const sent = (calls.find((c) => c.method === "wallet_sendCalls")?.params?.[0] as { calls: { data: string }[] }).calls;
  expect(sent.map((c) => c.data)).toEqual(triple.map((c) => c.data));
});

test("send_calls refuses an Aave repay pair without the revoke of its allowance", async ({ page }) => {
  await installMockEIP6963Providers(page, [anvilWallet({ atomicStatus: "ready" })]);
  await page.clock.setFixedTime(PAGE_NOW);
  await page.route("**/session", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { sendCalls: SessionSendCalls };
    body.sendCalls.calls.pop();
    await route.fulfill({ response, json: body });
  });
  const op = await startSendCalls(repayTriple());
  expect(op.ok, op.error).toBe(true);
  await page.goto(op.url!);
  await expectSendCallsRefused(page, "approval_not_paired");
});

test("Go refuses an Aave repay pair without its revoke before any page opens", async () => {
  const op = await startSendCalls(repayTriple().slice(0, 2));
  expect(op.ok).toBe(false);
  expect(op.error).toContain("invalid send calls request");
  expect(op.url).toBeUndefined();
});

// The local test network has no public address, so the 4902 guidance names its
// loopback address. The page still calls only wallet_switchEthereumChain (DA-14).
const LOCAL_RPC_URL = "http://127.0.0.1:47123";

test("20. 4902 on 31337 shows the local test network address", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: SEPOLIA_CHAIN_HEX,
      switchBehavior: "unrecognized_4902",
    },
  ]);
  const op = await harness.send({ cmd: "start_switch", chainId: ANVIL_CHAIN_ID, localRpc: LOCAL_RPC_URL });
  expect(op.ok).toBe(true);
  await page.goto(op.url!);
  await expect(page.locator("#status-text")).toHaveText("Anvil is not configured in MockMask.");
  const guidance = (await page.locator("#guidance-box").textContent()) ?? "";
  expect(guidance).toContain(`- RPC URL: ${LOCAL_RPC_URL}`);
  expect(guidance).toContain("31337");
  expect(guidance).toContain(ANVIL_CHAIN_HEX);
  expect(guidance).not.toContain("enter your own RPC URL");
  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.map((c) => c.method)).toEqual(["wallet_switchEthereumChain"]);
  const st = await harness.send({ cmd: "state" });
  expect(st.results?.[0]?.status).toBe("unrecognized_chain");
  expect(st.results?.[0]?.errorCode).toBe("4902");
});

test("21. Connect and switch on 31337 succeed", async ({ page }) => {
  await installMockEIP6963Providers(page, [
    {
      uuid: "mm",
      name: "MockMask",
      rdns: "io.mockmask",
      accounts: [ADDR_PRIMARY_LOWER],
      chainIdHex: ANVIL_CHAIN_HEX,
      switchBehavior: "ok",
    },
  ]);
  const connect = await harness.send({ cmd: "start_connect" });
  expect(connect.ok).toBe(true);
  await page.goto(connect.url!);
  // A single wallet connects without a choice.
  await expect(page.locator("#status-text")).toHaveText("Wallet connected.");
  let st = await harness.send({ cmd: "state" });
  expect(st.walletState).toEqual({ connected: true, address: ADDR_PRIMARY_CHECKSUM, chainId: ANVIL_CHAIN_ID });

  const sw = await harness.send({ cmd: "start_switch", chainId: ANVIL_CHAIN_ID, localRpc: LOCAL_RPC_URL });
  expect(sw.ok).toBe(true);
  // The page clears its fragment, so the next operation's URL differs only by its fragment and
  // would not load the page again. A blank document in between makes it load, as a new tab does.
  await page.goto("about:blank");
  await page.goto(sw.url!);
  await expect(page.locator("#status-text")).toHaveText("Switched to Anvil.");
  const calls = await assertOnlyAllowedRPCMethods(page);
  expect(calls.some((c) => c.method === "wallet_addEthereumChain")).toBe(false);
  expect(calls.slice(-3).map((c) => c.method)).toEqual(["wallet_switchEthereumChain", "eth_chainId", "eth_accounts"]);
  st = await harness.send({ cmd: "state" });
  expect(st.walletState).toEqual({ connected: true, address: ADDR_PRIMARY_CHECKSUM, chainId: ANVIL_CHAIN_ID });
  expect(st.results?.map((r) => `${r.kind}:${r.status}`)).toEqual(["connect:ok", "switch:ok"]);
});

// Lighter's testnet L1CoreMessaging calls (DA-96) decode on Sepolia only, against the
// page's own pinned address, with exact parity to Go's view.
const LIGHTER = "0x3c2e94e027194142b47D6A28C644bdFB670133eA";
const LIGHTER_ROLES = { [LIGHTER]: "lighter_messaging" };
const LIGHTER_VENUE = { venue: "Lighter testnet", venueContract: LIGHTER };

function lighterSession(dataHex: string, view: CallView, to = LIGHTER): SessionSignCall {
  return { from: ADDR_PRIMARY_CHECKSUM, to, valueHex: "0x0", dataHex, gasHex: GAS_HEX, view, roles: LIGHTER_ROLES, tokens: {} };
}

test("The page decodes and states each Lighter call", () => {
  const order = calldata("3873d062", 7n, 4095n, 100n, 165000n, 1n, 0n);
  const orderView: CallView = {
    kind: "lighter_create_order",
    target: LIGHTER,
    ...LIGHTER_VENUE,
    lighter: { account: "7", market: "4095", base: "100", price: "165000", side: "sell", orderType: "limit" },
  };
  const got = prepareSignCall(lighterSession(order, orderView), PAGE_NOW, SEPOLIA_CHAIN_ID);
  expect(got.ok ? got.summary : got.errorCode).toBe(
    "Sell 100 size units on market 4095 at price 165000 (limit order, Lighter testnet, your account 7)"
  );

  const cancel = calldata("a4b6f756", 7n);
  const cancelView: CallView = { kind: "lighter_cancel_all_orders", target: LIGHTER, ...LIGHTER_VENUE, lighter: { account: "7" } };
  const gotCancel = prepareSignCall(lighterSession(cancel, cancelView), PAGE_NOW, SEPOLIA_CHAIN_ID);
  expect(gotCancel.ok ? gotCancel.summary : gotCancel.errorCode).toBe("Cancel every open order of your account 7 (Lighter testnet)");

  const withdraw = calldata("d20191bd", 7n, 3n, 0n, 2500000n);
  const withdrawView: CallView = {
    kind: "lighter_withdraw",
    target: LIGHTER,
    ...LIGHTER_VENUE,
    lighter: { account: "7", asset: "3", route: "0", base: "2500000" },
  };
  const gotWithdraw = prepareSignCall(lighterSession(withdraw, withdrawView), PAGE_NOW, SEPOLIA_CHAIN_ID);
  expect(gotWithdraw.ok ? gotWithdraw.summary : gotWithdraw.errorCode).toBe(
    "Withdraw 2500000 units of asset 3 from your account 7 (Lighter testnet) to your own address"
  );
});

test("The page refuses a Lighter call that differs from the view, is too wide, or goes elsewhere", () => {
  const view: CallView = {
    kind: "lighter_create_order",
    target: LIGHTER,
    ...LIGHTER_VENUE,
    lighter: { account: "7", market: "4095", base: "100", price: "165000", side: "buy", orderType: "market" },
  };
  const good = calldata("3873d062", 7n, 4095n, 100n, 165000n, 0n, 1n);
  expect(prepareSignCall(lighterSession(good, view), PAGE_NOW, SEPOLIA_CHAIN_ID).ok).toBe(true);
  const refused = (data: string, v: CallView = view, to = LIGHTER, chain = SEPOLIA_CHAIN_ID) => {
    const got = prepareSignCall(lighterSession(data, v, to), PAGE_NOW, chain);
    return got.ok ? "ok" : got.errorCode;
  };
  // The view says buy, the calldata sells.
  expect(refused(withWord(good, 4, 1n))).toBe("payload_view_mismatch");
  // A size of 2^48 does not fit uint48; side 2 and order type 2 are not 0 or 1.
  expect(refused(withWord(good, 2, 1n << 48n))).toBe("calldata_not_canonical");
  expect(refused(withWord(good, 4, 2n))).toBe("calldata_not_canonical");
  expect(refused(withWord(good, 5, 2n))).toBe("calldata_not_canonical");
  // A zero size or price is refused.
  expect(refused(withWord(good, 2, 0n))).toBe("calldata_not_canonical");
  expect(refused(withWord(good, 3, 0n))).toBe("calldata_not_canonical");
  // The same role on Anvil names an address the page does not pin there.
  expect(refused(good, view, LIGHTER, ANVIL_CHAIN_ID)).not.toBe("ok");
});
