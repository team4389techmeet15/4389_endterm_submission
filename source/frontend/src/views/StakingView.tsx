import { useEffect, useState } from "preact/hooks";
import { desktopAPI, subscribeNotices, type StakingAction, type StakingPosition } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { useStore } from "../lib/store";
import { store } from "../state/app";
import { SelectField, Skeleton, TextField } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

// Lido liquid staking on Ethereum Sepolia (DA-86). Go checks,
// simulates, reviews natively, and opens the wallet for every action.

const ACTIONS: ReadonlyArray<{ value: StakingAction; label: string; unit: string }> = [
  { value: "submit", label: "Stake ETH for stETH", unit: "ETH" },
  { value: "approve", label: "Approve stETH for wrapping (exact amount)", unit: "stETH" },
  { value: "wrap", label: "Wrap stETH into wstETH", unit: "stETH" },
  { value: "unwrap", label: "Unwrap wstETH into stETH", unit: "wstETH" },
];

export function StakingView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  return (
    <Panel title="Lido staking">
      {wallet?.address && activeRPC ? (
        <StakingBody key={`${wallet.address}|${activeRPC}`} />
      ) : (
        <p class="field-help">Connect a browser wallet and activate a Sepolia RPC profile to stake.</p>
      )}
    </Panel>
  );
}

function StakingBody() {
  const [pos, setPos] = useState<StakingPosition | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [action, setAction] = useState<StakingAction>("submit");
  const [amount, setAmount] = useState("");
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");

  useEffect(() => {
    let active = true;
    setBusy("load");
    desktopAPI.getStakingPosition().then((p) => {
      if (active) setPos(p);
    }).catch((err: unknown) => {
      if (active) setError(errorText(err));
    }).finally(() => {
      if (active) setBusy("");
    });
    return () => { active = false; };
  }, [refresh]);

  useEffect(() => subscribeNotices((n) => {
    if (n.kind === "staking.updated" || n.kind === "wallet.result") {
      setRefresh((x) => x + 1);
    }
  }), []);

  const unit = ACTIONS.find((a) => a.value === action)?.unit ?? "ETH";
  const base = toBaseUnits(amount);

  async function submit() {
    if (base === null) {
      setError("Enter a positive amount with at most 18 decimals.");
      return;
    }
    setBusy("action");
    setError("");
    setStatus("");
    try {
      const op = await desktopAPI.requestStakingAction(action, base);
      setStatus(`Wallet opened. Check that it shows matching code ${op.matchingCode}. The action settles here after 2 confirmations.`);
    } catch (err: unknown) {
      setError(errorText(err));
    } finally {
      setBusy("");
      setRefresh((x) => x + 1);
    }
  }

  if (!pos && busy === "load") {
    return <Skeleton />;
  }
  return (
    <div>
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
      {pos && (
        <>
          <dl class="facts facts-compact">
            <dt>ETH</dt>
            <dd class="mono">{units(pos.eth)}</dd>
            <dt>stETH</dt>
            <dd class="mono">{units(pos.steth)}</dd>
            <dt>wstETH</dt>
            <dd class="mono">{units(pos.wsteth)}</dd>
            <dt>Approved for wrapping</dt>
            <dd class="mono">{units(pos.allowance)} stETH</dd>
            <dt>1 wstETH</dt>
            <dd class="mono">{units(pos.stethPerWsteth)} stETH</dd>
          </dl>
          <p class="field-help">
            Read at Sepolia block {pos.block}. {pos.paused ? "Lido staking is paused." : `Stake limit now ${units(pos.stakeLimit)} ETH.`} Withdrawing stETH back to ETH is not available on Sepolia.
          </p>
        </>
      )}
      <form class="row-form" onSubmit={(e) => { e.preventDefault(); if (!busy) void submit(); }}>
        <SelectField label="Action" value={action} onChange={(v) => setAction(v as StakingAction)}
          options={ACTIONS.map((a) => ({ value: a.value, label: a.label }))} />
        <TextField label={`Amount of ${unit}`} value={amount} onInput={setAmount} placeholder="0.01" maxLength={40}
          help={action === "wrap" ? "Approve the same exact amount first and wait for it to confirm." : undefined} />
        <div class="row-form-actions">
          <Button type="submit" variant="pri" busy={busy === "action"} disabled={!!busy || base === null}>Simulate and review</Button>
          <Button disabled={!!busy} onClick={() => setRefresh((x) => x + 1)}>Refresh</Button>
        </div>
      </form>
      {pos && pos.history.length > 0 && (
        <Table columns={[{ label: "Action" }, { label: "Amount" }, { label: "Status" }, { label: "Transaction" }]}>
          {pos.history.map((x) => (
            <tr key={x.operation}>
              <td>{x.action}</td>
              <td>{units(x.amount)}</td>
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

function toBaseUnits(s: string): string | null {
  const t = s.trim();
  if (!/^(0|[1-9]\d{0,30})(\.\d{1,18})?$/.test(t)) {
    return null;
  }
  const [whole, frac = ""] = t.split(".");
  const v = BigInt(whole + frac.padEnd(18, "0"));
  return v > 0n ? v.toString() : null;
}

function units(raw: string): string {
  if (!/^\d+$/.test(raw)) {
    return raw;
  }
  const v = BigInt(raw);
  const d = 10n ** 18n;
  const frac = (v % d).toString().padStart(18, "0").replace(/0+$/, "");
  return frac ? `${v / d}.${frac}` : `${v / d}`;
}
