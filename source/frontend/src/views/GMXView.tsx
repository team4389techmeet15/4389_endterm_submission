import { Badge } from "../ui/controls";
import { useEffect, useState } from "preact/hooks";
import { desktopAPI } from "../bridge/api";
import { formatWeiETH } from "../lib/format";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

type GMXState = Awaited<ReturnType<typeof desktopAPI.getGMXPositions>>;

const orderStatus: Record<string, string> = {
  awaiting_wallet: "Waiting for wallet",
  submitted: "Waiting for transaction confirmation",
  created: "Waiting for GMX keeper",
  executed: "Executed",
  cancelled: "Cancelled",
  frozen: "Frozen",
  reverted: "Transaction reverted",
  rejected: "Wallet rejected",
  error: "Wallet error",
  transaction_mismatch: "Transaction could not be verified",
};

const orderKind: Record<string, string> = {
  increase: "Open", decrease: "Close", stop_loss: "Stop-loss", take_profit: "Take-profit", cancel: "Cancel",
};

export function GMXView() {
  const [state, setState] = useState<GMXState>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState(false);
  const [revision, setRevision] = useState(0);

  useEffect(() => {
    let current = true;
    void desktopAPI.getGMXPositions().then((result) => {
      if (current) setState(result);
    }).catch(() => {
      if (current) setError(true);
    }).finally(() => {
      if (current) setLoading(false);
    });
    return () => { current = false; };
  }, [revision]);

  function refresh() {
    setLoading(true);
    setError(false);
    setRevision((value) => value + 1);
  }

  return (
    <Panel title="GMX V2 perpetuals" tools={<Button sm onClick={refresh} disabled={loading}>Refresh GMX</Button>}>
      {loading && <p role="status">Reading GMX on Arbitrum Sepolia…</p>}
      {error && <p role="status">Could not load GMX. Check your wallet connection and Arbitrum Sepolia read profile.</p>}
      {state && <>
        <p>Arbitrum Sepolia balance {state.arbitrumBalance ? formatWeiETH(state.arbitrumBalance) : "unavailable"}</p>
        <h3>Open positions</h3>
        {state.positionsUnavailable ? <p>Live positions unavailable.</p> :
          !state.positions?.length ? <p>No open positions.</p> :
          <Table columns={[{ label: "Position" }, { label: "Prices" }, { label: "Risk" }]}>{state.positions.map((position, index) => (
            <tr key={`${position.market}-${position.side}-${index}`}>
              <td>
                {position.side} {position.market} · {position.sizeUsd} USD · {position.collateral} {position.collateralAsset} collateral
                {position.leverage && <> · Leverage {position.leverage}x</>}
              </td>
              <td>
                Entry {position.entryPrice} USD
                {position.markPrice ? <> · Mark {position.markPrice} USD · Estimated P&amp;L {position.pnl} USD</> : <> · Mark and estimated P&amp;L unavailable</>}
              </td>
              <td>
                {position.liquidationPrice ? `Estimated liquidation price ${position.liquidationPrice} USD` : "Liquidation price unavailable"}
                {position.health && <> · <Badge tone={position.health === "ok" ? "success" : position.health === "warning" ? "warning" : "danger"}>
                  {position.health === "ok" ? "low risk" : position.health}
                </Badge> {position.distancePct}% to liquidation</>}
              </td>
            </tr>
          ))}</Table>}
        <h3>Recent tracked orders</h3>
        {!state.orders.length ? <p>No tracked orders.</p> : <Table columns={[{ label: "Order" }, { label: "Status" }, { label: "Transaction" }]}>{state.orders.slice(0, 5).map((order) => (
          <tr key={order.operation}>
            <td>{orderKind[order.kind] ?? order.kind}</td>
            <td>{orderStatus[order.status] ?? order.status}</td>
            <td>{order.hash && <span title={order.hash}>{order.hash.slice(0, 10)}…{order.hash.slice(-4)}</span>}</td>
          </tr>
        ))}</Table>}
      </>}
    </Panel>
  );
}
