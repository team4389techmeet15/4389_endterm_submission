import fs from "node:fs";
import { fileURLToPath } from "node:url";
import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

type Kind = "model" | "rpc";
type Row = { code: string; kind?: Kind; section: string };

// Every error code whose copy offers "Open Settings", with the section that button opens. Tor, the
// payment simulator and the chain data check are set in Privacy and checks.
// check_needs_click and auth_failed depend on whether the failing endpoint is a model or a network.
const settingsRows: Row[] = [
  { code: "auth_failed", kind: "rpc", section: "network" },
  { code: "auth_failed", kind: "model", section: "assistant" },
  { code: "auth_failed", section: "assistant" },
  { code: "endpoint_not_found", section: "assistant" },
  { code: "credential_missing", section: "assistant" },
  { code: "model_not_configured", section: "assistant" },
  { code: "rpc_not_configured", section: "network" },
  { code: "tor_down", section: "checks" },
  { code: "invalid_tor_socks", section: "checks" },
  { code: "simulation_unavailable", section: "checks" },
  { code: "simulate_v1_unsupported", section: "network" },
  { code: "invalid_execution_config", section: "checks" },
  { code: "browser_required", section: "wallet" },
  { code: "browser_unavailable", section: "wallet" },
  { code: "detector_unavailable", section: "privacy" },
  { code: "detector_failed", section: "privacy" },
  { code: "detector_loading", section: "privacy" },
  { code: "detector_untrusted", section: "privacy" },
  { code: "detector_not_own", section: "privacy" },
  { code: "simulator_not_ready", section: "checks" },
  { code: "simulator_required", section: "checks" },
  { code: "simulator_off", section: "checks" },
  { code: "simulator_relay_down", section: "checks" },
  { code: "simulator_slow", section: "checks" },
  { code: "simulation_failed", section: "checks" },
  { code: "helios_not_ready", section: "checks" },
  { code: "helios_behind", section: "checks" },
  { code: "helios_needs_setup", section: "checks" },
  { code: "rpc_stale_head", section: "network" },
  { code: "rpc_rate_limited", section: "network" },
  { code: "localnet_only", section: "network" },
  { code: "localnet_not_ready", section: "network" },
  { code: "check_needs_click", kind: "rpc", section: "network" },
  { code: "check_needs_click", kind: "model", section: "assistant" },
  { code: "check_needs_click", section: "assistant" },
];

// Codes whose copy has some other action, or none. None of them may carry a section.
const otherCodes = [
  "keychain_locked",
  "wallet_required",
  "conversation_read_only",
  "network_error",
  "not_a_known_code",
];

type Copy = { title: string; detail?: string; action?: string; section?: string };

async function describeAll(page: import("@playwright/test").Page, rows: Array<{ code: string; kind?: Kind }>): Promise<Copy[]> {
  await gotoApp(page, "default");
  // Vite serves the source module itself, so the table runs against the real describeError.
  return page.evaluate(async ({ rows, modulePath }) => {
    const mod = await import(/* @vite-ignore */ modulePath);
    return rows.map((r) => mod.describeError(r.code, "", r.kind ? { kind: r.kind } : {}));
  }, { rows, modulePath: "/src/lib/errors.ts" });
}

test("every settings error opens its section", async ({ page }) => {
  const copies = await describeAll(page, settingsRows);
  copies.forEach((copy, i) => {
    const row = settingsRows[i];
    expect(copy.action, `${row?.code} ${row?.kind ?? ""} action`).toBe("settings");
    expect(copy.section, `${row?.code} ${row?.kind ?? ""} section`).toBe(row?.section);
  });
});

test("no error has a section without the settings action", async ({ page }) => {
  const copies = await describeAll(page, otherCodes.map((code) => ({ code })));
  copies.forEach((copy, i) => {
    expect(copy.action, `${otherCodes[i]} action`).not.toBe("settings");
    expect(copy.section, `${otherCodes[i]} section`).toBeUndefined();
  });
});

test("the new codes read as plain titles", async ({ page }) => {
  const codes = [
    "simulator_not_ready",
    "helios_not_ready",
    "check_needs_click",
    "localnet_only",
    "localnet_not_ready",
    "detector_not_own",
    "detector_unavailable",
    "detector_failed",
    "detector_loading",
    "detector_untrusted",
    "helios_behind",
    "rpc_stale_head",
    "rpc_rate_limited",
    "tor_down",
    "invalid_tor_socks",
    "restart_failed",
    "helper_unavailable",
  ];
  const copies = await describeAll(page, codes.map((code) => ({ code })));
  copies.forEach((copy, i) => {
    expect(copy.title, `${codes[i]} title`).not.toContain("_");
    expect(copy.detail ?? "", `${codes[i]} detail`).not.toContain("Code:");
    // Tor has no address field any more, and the user never sees the proxy's protocol name.
    for (const jargon of ["SOCKS", "clear the Tor", "leave empty", "failed closed"]) {
      expect(`${copy.title} ${copy.detail ?? ""}`, `${codes[i]} copy`).not.toContain(jargon);
    }
  });
  expect(copies[codes.indexOf("tor_down")]?.title).toBe("Tor is not ready, so nothing was sent.");
  expect(copies[codes.indexOf("detector_unavailable")]?.title).toBe("Privacy protection is not running");
  expect(copies[codes.indexOf("detector_unavailable")]?.detail).toBeUndefined();
  expect(copies[codes.indexOf("detector_failed")]?.title).toBe("Privacy protection is not running");
  expect(copies[codes.indexOf("detector_loading")]?.title).toBe("Privacy protection is starting");
});

// Each missing part of the payment check has its own title, and a failed step keeps its number.
test("simulator errors name the missing part", async ({ page }) => {
  await gotoApp(page, "default");
  const goStep =
    "The payment simulator stopped at step 2 of 14 of its check, so your wallet did not open. The simulator answered with error code -32603. Review again.";
  const copies: Copy[] = await page.evaluate(async ({ modulePath, goStep }) => {
    const mod = await import(/* @vite-ignore */ modulePath);
    return [
      mod.describeError("simulator_off", "Payment checks are off."),
      mod.describeError("simulator_relay_down", "The relay is down."),
      mod.describeError("simulator_not_ready", "Not answering yet."),
      mod.describeError("simulation_failed", goStep),
    ];
  }, { modulePath: "/src/lib/errors.ts", goStep });
  const titles = copies.map((c) => c.title);
  expect(new Set(titles).size, titles.join(" | ")).toBe(titles.length);
  for (const c of copies) {
    expect(c.title).not.toContain("_");
    expect(c.detail ?? "").not.toContain("Execution settings");
  }
  expect(copies[3]?.detail).toContain("step 2 of 14");
  expect(copies[3]?.detail).toContain("-32603");
});

// A settings case added to errors.ts without a row above fails here, so no code escapes the table.
test("the table lists every settings code in errors.ts", () => {
  const source = fs.readFileSync(fileURLToPath(new URL("../src/lib/errors.ts", import.meta.url)), "utf8");
  const body = source.slice(source.indexOf("switch (code)"));
  const found = new Set<string>();
  for (const m of body.matchAll(/((?:\n\s+case "\w+":)+)([\s\S]*?)(?=\n\s+case "|\n\s+default:)/g)) {
    if ((m[2] ?? "").includes('action: "settings"')) {
      for (const c of (m[1] ?? "").matchAll(/case "(\w+)"/g)) {
        found.add(c[1] ?? "");
      }
    }
  }
  expect([...found].sort()).toEqual([...new Set(settingsRows.map((r) => r.code))].sort());
});
