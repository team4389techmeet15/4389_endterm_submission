import { useEffect, useState } from "preact/hooks";
import { desktopAPI } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { toast } from "../state/app";
import { SelectField, TextField } from "../ui/controls";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

const feeOptions = [
  { value: "100", label: "0.01%" },
  { value: "500", label: "0.05%" },
  { value: "3000", label: "0.3%" },
  { value: "10000", label: "1%" },
];

type Pool = Awaited<ReturnType<typeof desktopAPI.getPoolState>>;
type Positions = Awaited<ReturnType<typeof desktopAPI.listMyPositions>>;

// The LP tab: owns the busy key and reports a failed request as a toast.
export function LPView() {
  const [busy, setBusy] = useState("");
  const run = async (key: string, fn: () => Promise<void>) => {
    setBusy(key);
    try {
      await fn();
    } catch (err: unknown) {
      toast(describeThrown(err).title, "error");
    } finally {
      setBusy("");
    }
  };
  return <LPPanel busy={busy} run={run} />;
}

function LPPanel({ busy, run }: { busy: string; run: (key: string, fn: () => Promise<void>) => Promise<void> }) {
  const [fee, setFee] = useState("3000");
  const [pool, setPool] = useState<Pool>();
  const [positions, setPositions] = useState<Positions>();
  const [offset, setOffset] = useState(0);
  const [revision, setRevision] = useState(0);
  const [poolFailed, setPoolFailed] = useState(false);
  const [positionsFailed, setPositionsFailed] = useState(false);
  const [action, setAction] = useState("mint");
  const [tokenId, setTokenID] = useState("");
  const [weth, setWeth] = useState("");
  const [usdc, setUsdc] = useState("");
  const [lowerPrice, setLowerPrice] = useState("");
  const [upperPrice, setUpperPrice] = useState("");
  const [percent, setPercent] = useState("100");
  const [notice, setNotice] = useState("");
  const deposit = action === "mint" || action === "increase";

  useEffect(() => {
    let current = true;
    setPool(undefined);
    setPoolFailed(false);
    void desktopAPI.getPoolState(Number(fee)).then((result) => {
      if (current) setPool(result);
    }).catch(() => { if (current) setPoolFailed(true); });
    return () => { current = false; };
  }, [fee, revision]);

  useEffect(() => {
    let current = true;
    setPositions(undefined);
    setPositionsFailed(false);
    void desktopAPI.listMyPositions(offset).then((result) => {
      if (current) setPositions(result);
    }).catch(() => { if (current) setPositionsFailed(true); });
    return () => { current = false; };
  }, [offset, revision]);

  function prepare() {
    setNotice("");
    void run("v3-liquidity", async () => {
      const op = await desktopAPI.requestLPAction({
        action, tokenId: action === "mint" ? "" : tokenId, fee: Number(fee), weth: weth || "0",
        usdc: usdc || "0", lowerPrice, upperPrice, percent,
      });
      setNotice(`Check matching code ${op.matchingCode} in your wallet. In chat, “show my liquidity history” tracks the result.`);
    });
  }

  return (
    <Panel title="Uniswap V3 liquidity">
      <SelectField label="WETH/USDC pool fee" value={fee} onChange={setFee} options={feeOptions} />
      {pool && <p>{pool.weth} WETH and {pool.usdc} USDC in the pool. Price {pool.price} USDC per WETH, tick {pool.tick}, active liquidity {pool.liquidity}.</p>}
      {poolFailed && <p role="status">Pool data unavailable. Check the Ethereum Sepolia RPC.</p>}
      {positionsFailed && <p role="status">Positions unavailable. Connect or watch a wallet on Ethereum Sepolia.</p>}
      {positions && positions.positions.length === 0 && <p>No supported positions on this page.</p>}
      {positions && positions.positions.length > 0 && (
        <Table columns={[{ label: "Position" }, { label: "Liquidity" }, { label: "Owed or accrued" }]}>{positions.positions.map((position) => (
          <tr key={position.tokenId}>
            <td><Button sm variant="ghost" onClick={() => { setTokenID(position.tokenId); setAction("increase"); }}>Position #{position.tokenId}</Button></td>
            <td>{position.weth} WETH and {position.usdc} USDC</td>
            <td>{position.feesWeth} WETH and {position.feesUsdc} USDC</td>
          </tr>
        ))}</Table>
      )}
      <div class="row">
        <Button disabled={offset === 0} onClick={() => setOffset((value) => Math.max(0, value - 20))}>Previous positions</Button>
        <Button disabled={!positions?.hasMore} onClick={() => setOffset((value) => value + 20)}>Next positions</Button>
        <Button onClick={() => setRevision((value) => value + 1)}>Refresh</Button>
      </div>
      <SelectField label="Liquidity action" value={action} onChange={setAction} options={[
        { value: "mint", label: "Add new position" },
        { value: "increase", label: "Increase position" },
        { value: "decrease", label: "Remove liquidity and collect" },
        { value: "collect", label: "Collect owed tokens" },
        { value: "burn", label: "Close empty position" },
      ]} />
      {action !== "mint" && <TextField label="Position token ID" value={tokenId} onInput={setTokenID} />}
      {deposit && <>
        <TextField label="WETH amount" value={weth} onInput={setWeth} />
        <TextField label="USDC amount" value={usdc} onInput={setUsdc} />
      </>}
      {action === "mint" && <>
        <TextField label="Lower price (USDC per WETH)" value={lowerPrice} onInput={setLowerPrice} />
        <TextField label="Upper price (USDC per WETH)" value={upperPrice} onInput={setUpperPrice} />
      </>}
      {action === "decrease" && <TextField label="Liquidity to remove (%)" value={percent} onInput={setPercent} />}
      <Button variant="pri" disabled={!!busy || (action === "mint" ? !lowerPrice || !upperPrice : !tokenId) || (deposit && !weth && !usdc)} onClick={prepare}>Review V3 liquidity action</Button>
      {notice && <p role="status">{notice}</p>}
    </Panel>
  );
}
