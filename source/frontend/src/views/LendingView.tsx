import { Fragment } from "preact";
import { useEffect, useState } from "preact/hooks";
import { desktopAPI, subscribeNotices, type LendingAsset, type LendingPosition } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { useStore } from "../lib/store";
import { store } from "../state/app";
import { SelectField, Skeleton, TextField } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

// Aave V3 lending on Ethereum Sepolia (DA-85). Go validates, simulates, and
// opens the wallet for every action; this view collects input and shows state.

const ASSETS: ReadonlyArray<{ value: LendingAsset; label: string }> = [
  { value: "USDC", label: "Aave test USDC" },
  { value: "WETH", label: "Aave test WETH" },
  { value: "LINK", label: "Aave test LINK" },
];

type Action = "approve" | "supply" | "withdraw";

export function LendingView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  return (
    <Panel title="Aave V3 lending">
      {wallet?.address && activeRPC ? (
        <LendingBody key={`${wallet.address}|${activeRPC}`} />
      ) : (
        <p class="field-help">Connect a browser wallet and activate a Sepolia RPC profile to lend.</p>
      )}
    </Panel>
  );
}

function LendingBody() {
  const [position, setPosition] = useState<LendingPosition | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [asset, setAsset] = useState<LendingAsset>("WETH");
  const [action, setAction] = useState<Action>("approve");
  const [amount, setAmount] = useState("");
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");

  useEffect(() => {
    let active = true;
    setBusy("load");
    desktopAPI.getLendingPosition().then((p) => {
      if (active) setPosition(p);
    }).catch((err: unknown) => {
      if (active) setError(errorText(err));
    }).finally(() => {
      if (active) setBusy("");
    });
    return () => { active = false; };
  }, [refresh]);

  useEffect(() => subscribeNotices((n) => {
    if (n.kind === "lending.updated" || n.kind === "wallet.result") {
      setRefresh((x) => x + 1);
    }
  }), []);

  const reserve = position?.reserves.find((r) => r.asset === asset);
  const decimals = reserve?.decimals ?? (asset === "USDC" ? 6 : 18);
  const base = toBaseUnits(amount, decimals);

  async function submit() {
    if (base === null) {
      setError(`Enter a positive amount with at most ${decimals} decimals.`);
      return;
    }
    setBusy("action");
    setError("");
    setStatus("");
    try {
      const op = await desktopAPI.requestLendingAction(action, asset, base);
      setStatus(`Wallet opened. Check that it shows matching code ${op.matchingCode}. The action settles here after 2 confirmations.`);
    } catch (err: unknown) {
      setError(errorText(err));
    } finally {
      setBusy("");
      setRefresh((x) => x + 1);
    }
  }

  if (!position && busy === "load") {
    return <Skeleton />;
  }
  return (
    <div>
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
      {position && (
        <dl class="facts facts-compact">
          {position.reserves.map((r) => (
            <Fragment key={r.asset}>
              <dt>{r.asset}</dt>
              <dd class="mono">
                wallet {units(r.available, r.decimals)}, supplied {units(r.supplied, r.decimals)}
                {r.supplyRoom === "0" ? " (reserve full, supply closed)" : ""}
              </dd>
            </Fragment>
          ))}
        </dl>
      )}
      {position && <p class="field-help">Read at Sepolia block {position.block}.</p>}

      <form class="row-form" onSubmit={(e) => { e.preventDefault(); if (!busy) void submit(); }}>
        <SelectField label="Reserve" value={asset} onChange={(v) => setAsset(v as LendingAsset)} options={ASSETS} />
        <SelectField label="Action" value={action} onChange={(v) => setAction(v as Action)} options={[
          { value: "approve", label: "Approve the exact supply amount" },
          { value: "supply", label: "Supply" },
          { value: "withdraw", label: "Withdraw" },
        ]} />
        <TextField label={`Amount of ${asset}`} value={amount} onInput={setAmount} placeholder="0.01" maxLength={40}
          help={action === "supply" ? "Approve the same exact amount first and wait for it to confirm." : undefined} />
        <div class="row-form-actions">
          <Button type="submit" variant="pri" busy={busy === "action"} disabled={!!busy || base === null}>Simulate and review</Button>
          <Button disabled={!!busy} onClick={() => setRefresh((x) => x + 1)}>Refresh</Button>
        </div>
      </form>

      {position && position.history.length > 0 && (
        <Table columns={[{ label: "Action" }, { label: "Amount" }, { label: "Status" }, { label: "Transaction" }]}>
          {position.history.map((x) => (
            <tr key={x.operation}>
              <td>{x.action}</td>
              <td>{units(x.amount, position.reserves.find((r) => r.asset === x.asset)?.decimals ?? 18)} {x.asset}</td>
              <td>{x.status.replace(/_/g, " ")}</td>
              <td class="mono">{x.hash ?? "–"}</td>
            </tr>
          ))}
        </Table>
      )}
    </div>
  );
}

function errorText(err: unknown): string {
  const copy = describeThrown(err, { kind: "rpc" });
  return copy.detail ? `${copy.title} ${copy.detail}` : copy.title;
}

// toBaseUnits converts a plain decimal to an integer base-unit string, or null.
function toBaseUnits(s: string, decimals: number): string | null {
  const t = s.trim();
  if (!new RegExp(`^(0|[1-9]\\d{0,30})(\\.\\d{1,${decimals}})?$`).test(t)) {
    return null;
  }
  const [whole, frac = ""] = t.split(".");
  const v = BigInt(whole + frac.padEnd(decimals, "0"));
  return v > 0n ? v.toString() : null;
}

function units(raw: string, decimals: number): string {
  if (!/^\d+$/.test(raw)) {
    return raw;
  }
  const v = BigInt(raw);
  const d = 10n ** BigInt(decimals);
  const frac = (v % d).toString().padStart(decimals, "0").replace(/0+$/, "");
  return frac ? `${v / d}.${frac}` : `${v / d}`;
}
