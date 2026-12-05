import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type GetPositionsResponse, type PositionView } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { formatWeiETH } from "../lib/format";
import { useStore } from "../lib/store";
import { store } from "../state/app";
import { Skeleton } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

// Trading positions and P&L (DA-84). Values come from Go as exact
// integer strings; this view only formats them.
export function PositionsView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  const scope = `${wallet?.address}|${activeRPC}`;
  return (
    <Panel id="positions" title="Positions">
      {wallet?.address && activeRPC ? (
        <PositionsBody key={scope} />
      ) : (
        <p class="field-help">Connect or watch an account and activate a Sepolia RPC profile to see positions.</p>
      )}
    </Panel>
  );
}

function PositionsBody() {
  const [data, setData] = useState<GetPositionsResponse | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [refresh, setRefresh] = useState(0);

  useEffect(() => {
    let active = true;
    setBusy(true);
    setError("");
    desktopAPI.getPositions().then((res) => {
      if (active) setData(res);
    }).catch((err: unknown) => {
      if (active) {
        const copy = describeThrown(err, { kind: "rpc" });
        setError(copy.detail ? `${copy.title} ${copy.detail}` : copy.title);
      }
    }).finally(() => {
      if (active) setBusy(false);
    });
    return () => { active = false; };
  }, [refresh]);

  if (error) {
    return (
      <>
        <Banner tone="error" title={error} live />
        <Button onClick={() => setRefresh((n) => n + 1)}>Try again</Button>
      </>
    );
  }
  if (!data) {
    return <Skeleton />;
  }
  return (
    <>
      {data.positions.length === 0 ? (
        <p class="field-help">No tradable assets on this network.</p>
      ) : (
        <Table columns={POSITION_COLUMNS}>{data.positions.map((p) => <PositionRow key={p.asset} p={p} />)}</Table>
      )}
      <p class="field-help">
        Priced in {data.quote} at block {data.block}. Tracked amounts come from trades made in this app; held is the wallet balance.
      </p>
      <Button disabled={busy} onClick={() => setRefresh((n) => n + 1)}>
        {busy ? "Refreshing" : "Refresh"}
      </Button>
    </>
  );
}

const POSITION_COLUMNS = [
  { label: "Asset" },
  { label: "Held", cls: "r" },
  { label: "Tracked", cls: "r" },
  { label: "Cost", cls: "r" },
  { label: "Entry price", cls: "r" },
  { label: "Value if sold now", cls: "r" },
  { label: "Unrealized", cls: "r" },
  { label: "Realized", cls: "r" },
  { label: "Network fees", cls: "r" },
  { label: "Fills", cls: "r" },
];

// One row per tradable asset; a value Go does not supply shows a dash.
function PositionRow({ p }: { p: PositionView }) {
  return (
    <tr>
      <td>{p.asset}</td>
      <td class="r mono">{units(p.held, p.decimals)} {p.asset}</td>
      <td class="r mono">
        {units(p.tracked, p.decimals)} {p.asset}
        {p.untracked !== "0" && <small class="mut"> · {units(p.untracked, p.decimals)} {p.asset} sold without recorded cost</small>}
      </td>
      <td class="r mono">{formatWeiETH(p.costWei)}</td>
      <td class="r mono">{p.entryPrice ? `${p.entryPrice} ${p.asset} per ETH` : "—"}</td>
      <td class="r mono">
        {p.exitValueWei ? formatWeiETH(p.exitValueWei) : "—"}
        {p.exitValueWei && <small class="mut"> · mark {p.markPrice} {p.asset} per ETH</small>}
      </td>
      <td class="r mono">{p.exitValueWei ? signedETH(p.unrealizedWei ?? "0") : "—"}</td>
      <td class="r mono">{signedETH(p.realizedWei)}</td>
      <td class="r mono">{formatWeiETH(p.feesWei)}</td>
      <td class="r">{p.fills}</td>
    </tr>
  );
}

function signedETH(wei: string): string {
  return wei.startsWith("-") ? `-${formatWeiETH(wei.slice(1))}` : formatWeiETH(wei);
}

// units formats an integer base-unit string with the given decimals, exactly.
function units(raw: string, decimals: number): string {
  if (!/^\d+$/.test(raw)) {
    return raw;
  }
  const v = BigInt(raw);
  const d = 10n ** BigInt(decimals);
  const whole = v / d;
  const frac = (v % d).toString().padStart(decimals, "0").replace(/0+$/, "");
  return frac ? `${whole}.${frac}` : `${whole}`;
}
