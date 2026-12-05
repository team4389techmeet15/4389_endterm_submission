// DEV ONLY: scenario switcher and simulated native dialogs for the Vite dev server.
import { render } from "preact";
import { useEffect, useState } from "preact/hooks";
import { onDialogs, type DevDialog } from "./dialogs";
import "./dev.css";

const scenarios = [
  "ready",
  "first-run",
  "empty",
  "streaming",
  "hosted",
  "hosted-stream",
  "read-only",
  "interrupted",
  "model-unreachable",
  "keychain-locked",
  "slow",
  "boot-error",
  "wallet-connected",
  "watch-only",
  "operation",
  "wrong-chain",
  "wallet-declined",
  "unrecognized-chain",
  "bridge-unavailable",
  "no-provider",
  "wrong-wallet",
  "chain-mismatch",
  "balance",
  "history-write-failed",
  "corrupt-history",
  "storage-unavailable",
];

function setParam(key: string, value: string): void {
  const p = new URLSearchParams(window.location.search);
  p.set(key, value);
  window.location.search = p.toString();
}

function Panel() {
  const params = new URLSearchParams(window.location.search);
  const [open, setOpen] = useState(false);
  const [dialogs, setDialogs] = useState<DevDialog[]>([]);
  useEffect(() => onDialogs(setDialogs), []);
  const hidePill = params.get("shots") === "1";
  const hideDialogs = params.get("hidedialogs") === "1";
  const top = dialogs[0];

  return (
    <>
      {!hidePill && (
        <div class="devp">
          {open ? (
            <div class="devp-box">
              <p class="devp-title">Dev mock (not in production builds)</p>
              <label>
                Scenario
                <select value={params.get("state") ?? "ready"} onChange={(e) => setParam("state", (e.currentTarget as HTMLSelectElement).value)}>
                  {scenarios.map((s) => (
                    <option key={s} value={s}>
                      {s}
                    </option>
                  ))}
                </select>
              </label>
              <label>
                Native dialogs
                <select value={params.get("dialogs") ?? "ask"} onChange={(e) => setParam("dialogs", (e.currentTarget as HTMLSelectElement).value)}>
                  <option value="ask">ask</option>
                  <option value="accept">auto-accept</option>
                  <option value="decline">auto-decline</option>
                </select>
              </label>
              <button type="button" onClick={() => setOpen(false)}>
                Close
              </button>
            </div>
          ) : (
            <button type="button" class="devp-pill" onClick={() => setOpen(true)}>
              DEV MOCK: {params.get("state") ?? "ready"}
            </button>
          )}
        </div>
      )}
      {top && !hideDialogs && <DialogSim key={top.id} dialog={top} />}
    </>
  );
}

function DialogSim({ dialog }: { dialog: DevDialog }) {
  const [value, setValue] = useState("");
  return (
    <div class="devd-scrim">
      <div class="devd" role="alertdialog" aria-label={dialog.title}>
        <p class="devd-tag">Simulated macOS dialog (dev only)</p>
        <p class="devd-title">{dialog.title}</p>
        <p class="devd-msg">{dialog.message}</p>
        {dialog.type === "confirm" && dialog.detail && <pre class="devd-detail">{dialog.detail}</pre>}
        {dialog.type === "secret" && (
          <input
            class="devd-input"
            type={dialog.title.includes("Key") ? "password" : "text"}
            placeholder={dialog.placeholder}
            value={value}
            onInput={(e) => setValue((e.currentTarget as HTMLInputElement).value)}
          />
        )}
        <div class="devd-actions">
          <button type="button" onClick={() => dialog.resolve({ ok: false, value: "" })}>
            Cancel
          </button>
          <button
            type="button"
            class={dialog.type === "confirm" && dialog.destructive ? "is-destructive" : "is-default"}
            onClick={() =>
              dialog.resolve({
                ok: true,
                value: value || (dialog.type === "secret" ? (dialog.title.includes("RPC") ? "https://ethereum-sepolia.example.org/v3/key" : dialog.title.includes("URL") ? "https://llm.example.net/v1" : "sk-dev") : ""),
              })
            }
          >
            {dialog.type === "confirm" ? dialog.confirmLabel : "Capture"}
          </button>
        </div>
      </div>
    </div>
  );
}

export function mountDevPanel(): void {
  const host = document.createElement("div");
  host.id = "dev-panel-root";
  document.body.appendChild(host);
  render(<Panel />, host);
}
