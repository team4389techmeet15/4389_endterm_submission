import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";
import { build } from "esbuild";

// Every code that Go or the bridge page can send to the window needs plain copy. This test
// reads their sources, so a new code without a row fails here.

const repo = new URL("../../", import.meta.url);
const source = (path) => readFileSync(new URL(path, repo), "utf8");

// errors.ts needs only BridgeError from the bridge module, which touches window on load.
const stubBridge = {
  name: "stub-bridge",
  setup(b) {
    b.onResolve({ filter: /\/bridge\/api$/ }, () => ({ path: "bridge", namespace: "stub" }));
    b.onLoad({ filter: /.*/, namespace: "stub" }, () => ({ contents: "export class BridgeError extends Error {}", loader: "js" }));
  },
};

async function load(entry) {
  const { outputFiles } = await build({
    entryPoints: [entry],
    platform: "node",
    format: "esm",
    bundle: true,
    write: false,
    plugins: [stubBridge],
  });
  return import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));
}

const codes = await load("src/lib/codes.ts");
const errors = await load("src/lib/errors.ts");

// The string constants of a Go file, by name.
function goConstants(text) {
  const out = new Map();
  for (const m of text.matchAll(/^\s*(?:const\s+)?(\w+)\s*=\s*"([^"\\]*)"\s*$/gm)) {
    out.set(m[1], m[2]);
  }
  return out;
}

// The entries of `var <name> = map[string]string{...}` in a Go file, with each key
// resolved through the constants of the same files.
function goTextMap(text, name, constants) {
  const block = new RegExp(`var ${name} = map\\[string\\]string\\{\\n([\\s\\S]*?)\\n\\}`).exec(text);
  assert.ok(block, `${name} not found`);
  const out = new Map();
  for (const m of block[1].matchAll(/^\s*(\w+):\s*("(?:[^"\\]|\\.)*"),?\s*$/gm)) {
    const code = constants.get(m[1]);
    assert.ok(code, `${name}: no constant ${m[1]}`);
    out.set(code, JSON.parse(m[2]));
  }
  assert.ok(out.size > 0, `${name} has no entries`);
  return out;
}

test("every proposal warning code of Go has Go's text", () => {
  // reviewWarning (internal/app/paylink.go) gives a code its text from these maps, so
  // they hold every code that a proposal's warnings can carry.
  const files = ["paylink.go", "ens.go", "account_safety.go"].map((f) => source(`internal/app/${f}`));
  const constants = new Map(files.flatMap((text) => [...goConstants(text)]));
  const want = new Map();
  for (const [file, name] of [[files[0], "paylinkWarningText"], [files[1], "ensWarningText"], [files[2], "safetyWarningText"]]) {
    for (const [code, text] of goTextMap(file, name, constants)) {
      want.set(code, text);
    }
  }
  assert.deepEqual(Object.fromEntries(want), codes.PROPOSAL_WARNING_TEXT);
  for (const [code, text] of want) {
    assert.equal(codes.proposalWarningText(code), text);
  }
  // Words of the request that the intent layer could not place show as typed.
  assert.equal(codes.proposalWarningText("for the rent"), "for the rent");
});

test("every allowance, grant and payment error code has its own copy", () => {
  const files = ["allowances.go", "grants_ui.go", "allowance_pay.go", "call_actions.go", "account_safety.go", "payments.go", "railgun_history.go", "wallet_rpc.go"];
  const found = new Set();
  for (const f of files) {
    const text = source(`internal/app/${f}`);
    for (const m of text.matchAll(/NewError\("([a-z0-9_]+)"/g)) found.add(m[1]);
    // Grant payment results carry a code that the grants view describes.
    for (const m of text.matchAll(/\bCode:\s*"([a-z0-9_]+)"/g)) found.add(m[1]);
  }
  for (const code of ["allowance_not_listed", "allowance_revoking", "grant_revoking", "revoke_unsupported", "nonce_changed", "name_changed",
    "allowance_unavailable", "allowance_declined", "allowance_busy", "unresolved_broadcast", "broadcast_unacknowledged", "allowance_resend_unavailable"]) {
    assert.ok(found.has(code), `the scan missed ${code}`);
  }
  for (const code of found) {
    const copy = errors.describeError(code, "message from go");
    assert.notEqual(copy.detail, `Code: ${code}`, `${code} has no copy in describeError`);
    assert.ok(!copy.title.includes(code) && !(copy.detail ?? "").includes(code), `${code} shows its code`);
  }
});

test("every error code of the bridge page has wallet copy", () => {
  const dir = new URL("internal/walletbridge/web/src/", repo);
  const found = new Set();
  for (const f of readdirSync(dir).filter((name) => name.endsWith(".ts"))) {
    const text = readFileSync(new URL(f, dir), "utf8");
    // Every literal in the value of an errorCode field, such as `code !== null ? String(code) : "sign_error"`.
    for (const field of text.matchAll(/errorCode:\s*([^,\n]+)/g)) {
      for (const m of field[1].matchAll(/"([a-z0-9_]+)"/g)) found.add(m[1]);
    }
    for (const m of text.matchAll(/refuseCall\([^;]*?,\s*"([a-z0-9_]+)"\)/g)) found.add(m[1]);
  }
  // Go's own codes for a wallet result (internal/app/execution_bridge.go, wallet.go).
  for (const m of source("internal/app/execution_bridge.go").matchAll(/ErrorCode\s*=\s*"error",\s*"([a-z0-9_]+)"/g)) found.add(m[1]);
  for (const code of ["approval_not_paired", "payload_view_mismatch", "batch_timeout", "sign_error", "wallet_save_failed"]) {
    assert.ok(found.has(code), `the scan missed ${code}`);
  }
  // These come with their own status (rejected, unrecognized_chain, atomic_unsupported,
  // no_provider), and the wallet page has a banner for each.
  const ownBanner = new Set(["4001", "4902", "atomic_unsupported", "no_provider"]);
  for (const code of found) {
    if (ownBanner.has(code)) continue;
    assert.ok(Object.hasOwn(codes.WALLET_ERROR_TEXT, code), `${code} has no row in WALLET_ERROR_TEXT`);
    assert.ok(!codes.walletErrorText(code).includes(code));
  }
  // A failed batch status and the wallet's own numeric codes get plain copy too.
  for (const code of ["batch_status_500", "-32603", "4100", undefined]) {
    const text = codes.walletErrorText(code);
    assert.ok(text.length > 0 && (code === undefined || !text.includes(code)), `${code} -> ${text}`);
  }
});
