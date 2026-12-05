import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Bundle the pure helpers of the record view alone, without a browser.
const { outputFiles } = await build({
  entryPoints: ["src/lib/record.ts"],
  platform: "node",
  format: "esm",
  bundle: true,
  write: false,
});
const record = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

function modelParty(cls, rawAddresses, rawHex64) {
  const summary = { messages: 6, tools: 4, handles: { MY_WALLET: 5, ADDR: 4 } };
  if (rawAddresses !== undefined) summary.rawAddresses = rawAddresses;
  if (rawHex64 !== undefined) summary.rawHex64 = rawHex64;
  return {
    purpose: "model", destination: "https://model.example", class: cls, attempts: 2, requestBytes: 10947,
    outcomes: { ok: 2 }, summary, firstAtMs: 1, lastAtMs: 2, sees: "Go sentence.",
  };
}

test("a nonzero tripwire warns only for a remote destination", () => {
  assert.deepEqual(record.tripwires(modelParty("remote", 1, 0)), [
    { label: "Raw addresses", count: 1, warn: true },
    { label: "Raw 64-digit hex values", count: 0, warn: false },
  ]);
  assert.deepEqual(record.tripwires(modelParty("local", 3, 2)).map((t) => t.warn), [false, false]);
  assert.deepEqual(record.tripwires(modelParty("unknown", 3, 2)).map((t) => t.warn), [false, false]);
  assert.deepEqual(record.tripwires(modelParty("remote", 0, 2)).map((t) => t.warn), [false, true]);
  assert.deepEqual(record.tripwires(modelParty("forwarding", 1, 0)).map((t) => t.warn), [true, false]);
});

test("tripwires appear only when Go set them, zero included", () => {
  const rpc = { ...modelParty("remote"), purpose: "rpc", summary: { methods: { eth_call: 3 } } };
  assert.deepEqual(record.tripwires(rpc), []);
  assert.equal(record.tripwires(modelParty("remote", 0, 0)).length, 2);
});

test("summary lines list every count, most frequent first", () => {
  assert.deepEqual(record.summaryLines({ methods: { eth_getBalance: 2, eth_call: 3, eth_blockNumber: 2 } }), [
    "RPC methods: eth_call 3, eth_blockNumber 2, eth_getBalance 2",
  ]);
  assert.deepEqual(record.summaryLines(modelParty("remote", 0, 0).summary), [
    "Message entries sent, counted per request: 6",
    "Tool definitions sent, counted per request: 4",
    "Handles by kind: MY_WALLET 5, ADDR 4",
  ]);
  assert.deepEqual(record.summaryLines({ queryBytes: 23, unparsed: 1 }), [
    "Total length of search queries: 23 bytes",
    "Requests that were not the expected JSON: 1",
  ]);
  assert.deepEqual(record.summaryLines({}), []);
  assert.deepEqual(record.summaryLines({ methods: { eth_call: 2 }, nameLookups: 2 }), [
    "RPC methods: eth_call 2",
    "Requests that sent an ENS name you typed: 2",
  ]);
});

test("party facts state attempts, bytes and outcomes", () => {
  assert.equal(record.partyFacts(modelParty("remote")), "2 requests, 10947 bytes sent (ok 2)");
  assert.equal(record.partyFacts({ ...modelParty("remote"), attempts: 1, requestBytes: 0, outcomes: {} }), "1 request, 0 bytes sent");
  assert.equal(record.partyFacts({ ...modelParty("remote"), attempts: 3, outcomes: { failed: 1, ok: 2 } }), "3 requests, 10947 bytes sent (ok 2, failed 1)");
});

test("party classes and purposes have readable labels", () => {
  assert.deepEqual(record.partyClass("remote"), { label: "Remote", tone: "hosted" });
  assert.deepEqual(record.partyClass("local"), { label: "Local", tone: "local" });
  assert.deepEqual(record.partyClass("unknown"), { label: "Not recorded", tone: "neutral" });
  assert.deepEqual(record.partyClass("forwarding"), { label: "Forwarding", tone: "hosted" });
  assert.deepEqual(record.partyClass("new_class"), { label: "new_class", tone: "neutral" });
  assert.equal(record.purposeLabel("sim"), "Simulation");
  assert.equal(record.purposeLabel("detect"), "Privacy detector");
  assert.equal(record.purposeLabel("wallet_relay"), "Wallet RPC reads (relay)");
  assert.equal(record.purposeLabel("wallet_relay_broadcast"), "Wallet transaction broadcast (relay)");
  assert.equal(record.purposeLabel("new_purpose"), "new_purpose");
});

test("turn steps keep their stored codes", () => {
  assert.equal(
    record.turnStepLine({ n: 1, kind: "model", tool: "wallet_propose_transfer", argsJson: "{}", outcome: "call" }),
    "Step 1: model, tool wallet_propose_transfer, outcome call",
  );
  assert.equal(record.turnStepLine({ n: 3, kind: "repair", outcome: "recovered", code: "bad_args" }), "Step 3: repair, outcome recovered, code bad_args");
});

const asked = {
  hash: "a1", intact: true, current: true,
  entry: {
    v: 1, kind: "asked", subject: "payment", turn: "turn_1", message: 3, text: "send 1.5 USDC to [ADDR_2]", intent: "ff",
    constraints: { recipients: ["[ADDR_2]"], amount: "1.5", asset: "USDC", chain: 31337, mode: "send" }, atMs: 1,
  },
};

test("request constraints read as plain lines", () => {
  assert.deepEqual(record.constraintLines(asked.entry.constraints), [
    "Recipient [ADDR_2]",
    "Amount 1.5 USDC",
    "Network Anvil",
    "Mode send",
  ]);
  assert.deepEqual(record.constraintLines({ recipients: ["[RECIPIENT_1]", "[RECIPIENT_2]"], amount: "0.5", asset: "ETH", chain: 11155111, periodSeconds: 3600, expiresAt: 0, feeCapWei: "21000", choice: "opt_1" }), [
    "Recipients [RECIPIENT_1], [RECIPIENT_2]",
    "Amount 0.5 ETH every 3600 seconds",
    "Network Sepolia",
    "Network fee limit 21000 wei",
    "Your answer to the clarification: opt_1",
  ]);
});

test("signed calls and wallet answers read as plain lines", () => {
  assert.equal(record.callLine({ target: "token:USDC", valueWei: "0", dataHash: "ab", decoded: { kind: "erc20_transfer", recipient: "[ADDR_2]", amount: "1.5", asset: "USDC" } }),
    "Send 1.5 USDC to [ADDR_2] through the USDC token contract");
  assert.equal(record.callLine({ target: "[ADDR_2]", valueWei: "7", decoded: { kind: "eth_transfer", recipient: "[ADDR_2]", amount: "0.000000000000000007", asset: "ETH" } }),
    "Send 0.000000000000000007 ETH to [ADDR_2]");
  assert.equal(record.callLine({ target: "token:USDC", valueWei: "0", decoded: { kind: "erc20_approve", recipient: "[SPENDER]", amount: "0", asset: "USDC" } }),
    "Set the USDC allowance of [SPENDER] to 0 through the USDC token contract");
  assert.equal(record.callLine({ target: "contract:DelegationManager", valueWei: "0", decoded: { kind: "disable_delegation" } }),
    "Disable the grant at the DelegationManager");
  assert.equal(record.callLine({ target: "contract:Uniswap v3", valueWei: "0", decoded: { kind: "uniswap_v3_exact_in" } }),
    "A uniswap_v3_exact_in call to Uniswap v3, with 0 wei");
  assert.deepEqual(record.constraintLines({ recipients: [], amount: "", asset: "", chain: 31337 }), ["Network Anvil"]);
  assert.equal(record.callLine({ target: "[UNKNOWN_ADDRESS]", valueWei: "0", dataHash: "cd", decoded: { kind: "unknown" } }),
    "A call to [UNKNOWN_ADDRESS] that the app could not decode, with 0 wei");
  assert.equal(record.walletLine({ status: "ok", txHash: "abcd", chain: 31337 }), "Your wallet signed and sent it on Anvil. Transaction hash 0xabcd.");
  assert.equal(record.walletLine({ status: "ok", chain: 31337, returned: "beef" }), "Your wallet returned a signed grant on Anvil. Hash of the returned grant beef.");
  assert.equal(record.walletLine({ status: "rejected", errorCode: "4001" }), "Your wallet rejected the request (code 4001). Nothing was signed.");
  assert.equal(record.walletLine({ status: "no_provider" }), "No wallet answered the request. Nothing was signed.");
  assert.equal(record.walletLine({ status: "error" }), "The wallet reported an error. Nothing was signed.");
});

test("the link status names a broken link plainly", () => {
  const linked = { subject: "payment", action: "rev", asked: [asked], signed: [], linked: true, problems: [], compared: false, differences: [] };
  assert.deepEqual(record.linkStatus(linked), { ok: true, text: "Linked: each entry matches its hash and names the entry before it." });
  const broken = { ...linked, linked: false, problems: ["The signed entry does not link to the approval above."] };
  assert.deepEqual(record.linkStatus(broken), { ok: false, text: "These entries do not link. The signed entry does not link to the approval above." });
});

test("the comparison of signed calls with the request is stated", () => {
  const base = { subject: "payment", action: "rev", asked: [asked], signed: [], linked: true, problems: [] };
  assert.equal(record.matchLine({ ...base, compared: false, differences: [] }), "");
  assert.equal(record.matchLine({ ...base, compared: true, differences: [] }), "The signed calls pay the recipient, amount and asset you asked for, on the network you asked for.");
  assert.equal(record.matchLine({ ...base, compared: true, differences: ["recipient", "amount"] }), "The signed calls differ from what you asked: recipient, amount.");
});

test("decisions and handle legends read as plain text", () => {
  assert.equal(record.decisionLine("approved"), "You approved this dialog.");
  assert.equal(record.decisionLine("declined"), "You declined this dialog. Nothing was sent to your wallet.");
  assert.deepEqual(record.handleLines([{ handle: "[ADDR_2]", value: "0xA", turn: "turn_1" }, { handle: "[ADDR_2]", value: "0xB", turn: "turn_2" }, { handle: "[OWNER]", value: "0xC" }], "turn_1"), [
    "[ADDR_2] is 0xA",
    "[ADDR_2] is 0xB (in the chat of another request in this batch)",
    "[OWNER] is 0xC",
  ]);
});

test("a missing signed entry reads differently after an approval", () => {
  const base = { subject: "payment", action: "rev", asked: [asked], signed: [], linked: true, problems: [], compared: false, differences: [] };
  const approval = (decision) => ({ hash: "b2", intact: true, entry: { v: 1, kind: "approved", subject: "payment", action: "rev", binds: ["a1"], dialog: { title: "t", message: [], detail: [], confirm: "c", cancel: "x" }, decision, atMs: 1 } });
  assert.equal(record.noSignedLine({ ...base, approved: approval("approved") }), "No wallet answer is recorded.");
  assert.equal(record.noSignedLine({ ...base, approved: approval("declined") }), "Nothing was sent to your wallet.");
  assert.equal(record.noSignedLine(base), "Nothing was sent to your wallet.");
});

// errors.ts imports the bridge module, whose dev branch reads import.meta.env.
const errorsBundle = await build({
  entryPoints: ["src/lib/errors.ts"],
  platform: "node",
  format: "esm",
  bundle: true,
  write: false,
  define: { "import.meta.env.DEV": "false" },
});
const errors = await import("data:text/javascript;base64," + Buffer.from(errorsBundle.outputFiles[0].contents).toString("base64"));

test("record errors tell the user what to do", () => {
  assert.deepEqual(errors.describeError("record_failed", "The record could not be saved. Try again. If it keeps failing, reopen the app."), {
    title: "The record could not be saved. Try again. If it keeps failing, reopen the app.",
    detail: "Nothing was sent to your wallet.",
  });
  assert.deepEqual(errors.describeError("record_read_failed", "The record could not be read."), {
    title: "The record could not be read. Try again. If it keeps failing, reopen the app.",
  });
  assert.deepEqual(errors.describeError("trace_read_failed", "The trace could not be read."), {
    title: "The trace could not be read. Try again. If it keeps failing, reopen the app.",
  });
});
