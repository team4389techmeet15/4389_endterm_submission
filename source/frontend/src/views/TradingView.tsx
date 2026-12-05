import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, subscribeNotices, type FillReviewView, type OrderView } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { formatWeiETH } from "../lib/format";
import { useStore } from "../lib/store";
import { store } from "../state/app";
import { SelectField, Skeleton, TextField } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

// Trading orders (DA-84). Go validates every field; this view only
// collects input, lists orders, and shows the fill review Go prepared.

type Side = "sell_eth" | "sell_usdc";
type Kind = "limit" | "bracket" | "dca";

const SIDES: ReadonlyArray<{ value: Side; label: string }> = [
  { value: "sell_eth", label: "Sell ETH for USDC" },
  { value: "sell_usdc", label: "Sell USDC for ETH" },
];

export function TradingView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  const scope = `${wallet?.address}|${activeRPC}`;
  return (
    <Panel title="Orders">
      {wallet?.address && activeRPC ? (
        <OrdersBody key={scope} />
      ) : (
        <p class="field-help">Connect a browser wallet and activate a Sepolia RPC profile to trade.</p>
      )}
    </Panel>
  );
}

function errorText(err: unknown): string {
  const copy = describeThrown(err, { kind: "rpc" });
  return copy.detail ? `${copy.title} ${copy.detail}` : copy.title;
}

function OrdersBody() {
  const [orders, setOrders] = useState<OrderView[] | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const [busy, setBusy] = useState("");
  const [review, setReview] = useState<FillReviewView | null>(null);

  useEffect(() => {
    let active = true;
    desktopAPI.listOrders().then((res) => {
      if (active) setOrders(res.orders);
    }).catch((err: unknown) => {
      if (active) setError(errorText(err));
    });
    return () => { active = false; };
  }, [refresh]);

  // A fill request (requestFill) lands here: prepare that order's fill and show its
  // review at once; the user still approves and signs in the browser wallet.
  const pendingFill = useStore(store, (s) => s.pendingFill);
  useEffect(() => {
    if (!pendingFill) return;
    store.set({ pendingFill: null });
    void run(`prepare:${pendingFill}`, async () => {
      setReview((await desktopAPI.prepareOrderFill(pendingFill)).review);
      setTimeout(() => document.getElementById("trade-fill-review")?.scrollIntoView({ behavior: "smooth", block: "center" }), 50);
    });
  }, [pendingFill]);

  useEffect(() => subscribeNotices((n) => {
    if (n.kind.startsWith("trade.")) {
      setRefresh((x) => x + 1);
    }
  }), []);

  // "Review fill" on the order-ready strip prepares that order's review here.
  const ready = useStore(store, (s) => s.readyOrder);
  const reviewRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!ready?.review) {
      return;
    }
    store.set({ readyOrder: null });
    void run(`prepare:${ready.id}`, async () => { setReview((await desktopAPI.prepareOrderFill(ready.id)).review); });
  }, [ready]);
  useEffect(() => {
    reviewRef.current?.scrollIntoView({ block: "center" });
  }, [review]);

  async function run(key: string, fn: () => Promise<void>) {
    setBusy(key);
    setError("");
    setStatus("");
    try {
      await fn();
    } catch (err: unknown) {
      setError(errorText(err));
    } finally {
      setBusy("");
      setRefresh((x) => x + 1);
    }
  }

  if (!orders) {
    return <Skeleton />;
  }
  return (
    <div>
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
      <OrderForm busy={busy} run={run} onCreated={setStatus} />
      <div ref={reviewRef}>
      {review && (
        <div id="trade-fill-review">
        <ReviewCard
          review={review}
          busy={busy}
          onApprove={() => void run("approve", async () => {
            const res = await desktopAPI.approveOrderFill(review.orderId, review.riskHash);
            setReview(null);
            setStatus(`Wallet opened. Matching code ${res.operation.matchingCode}.`);
          })}
          onClose={() => setReview(null)}
        />
        </div>
      )}
      </div>
      {orders.length === 0 ? (
        <p class="field-help">No orders yet.</p>
      ) : (
        <Table columns={[{ label: "Order" }, { label: "Status" }, { label: "" }]}>
          {orders.map((o) => (
            <OrderRow
              key={o.id}
              o={o}
              busy={busy}
              onCancel={() => void run(`cancel:${o.id}`, async () => { await desktopAPI.cancelOrder(o.id); })}
              onPrepare={() => void run(`prepare:${o.id}`, async () => { setReview((await desktopAPI.prepareOrderFill(o.id)).review); })}
              onBudget={() => void run(`budget:${o.id}`, async () => {
                const op = await desktopAPI.approveOrderBudget(o.id);
                setStatus(`Wallet opened to approve this order's budget. Matching code ${op.matchingCode}. After it confirms, each fill is one signature.`);
              })}
            />
          ))}
        </Table>
      )}
      <Button disabled={!!busy} onClick={() => setRefresh((x) => x + 1)}>Refresh</Button>
    </div>
  );
}

function OrderForm(props: { busy: string; run: (key: string, fn: () => Promise<void>) => Promise<void>; onCreated: (s: string) => void }) {
  const [kind, setKind] = useState<Kind>("limit");
  const [side, setSide] = useState<Side>("sell_eth");
  const [amount, setAmount] = useState("");
  const [price, setPrice] = useState("");
  const [stop, setStop] = useState("");
  const [floor, setFloor] = useState("");
  const [target, setTarget] = useState("");
  const [hours, setHours] = useState("24");
  const [fills, setFills] = useState("7");
  const [expiryHours, setExpiryHours] = useState("24");
  const [expiryTouched, setExpiryTouched] = useState(false);
  const [dcaFloor, setDcaFloor] = useState("");

  const assetIn = side === "sell_eth" ? "ETH" : "USDC";
  const assetOut = side === "sell_eth" ? "USDC" : "ETH";
  // Prices are always USDC per ETH. Selling ETH wants a higher price; selling USDC a lower one.
  const limitOp = side === "sell_eth" ? "gte" : "lte";
  // A DCA must outlive its schedule: default the expiry to one period past the last fill.
  const dcaHours = Number(hours) * Math.max(Number(fills), 1);
  const expiresInS = Math.round((kind === "dca" && !expiryTouched ? dcaHours : Number(expiryHours)) * 3600);

  function submit() {
    void props.run("create", async () => {
      const base = { assetIn, assetOut, amountIn: amount.trim(), priceBase: "ETH", priceQuote: "USDC", expiresInS };
      if (kind === "limit") {
        await desktopAPI.createOrder({ ...base, kind: "limit", op: limitOp, price: price.trim() });
      } else if (kind === "bracket") {
        await desktopAPI.createBracket({ ...base, stop: stop.trim(), stopFloor: floor.trim(), takeProfit: target.trim() });
      } else {
        await desktopAPI.createOrder({
          ...base, kind: "dca", periodS: Math.round(Number(hours) * 3600), fills: Number(fills),
          ...(dcaFloor.trim() ? { floor: dcaFloor.trim() } : {}),
        });
      }
      props.onCreated(assetIn === "ETH"
        ? "Order created. The app watches the price while it is open."
        : "Order created. The app watches the price while it is open. Press \"Approve budget once\" on the order so each fill is a single signature.");
    });
  }

  return (
    <form class="row-form" onSubmit={(e) => { e.preventDefault(); if (!props.busy) submit(); }}>
      <SelectField label="Order type" value={kind} onChange={(v) => setKind(v as Kind)} options={[
        { value: "limit", label: "Limit" },
        { value: "bracket", label: "Stop-loss and take-profit" },
        { value: "dca", label: "Recurring (DCA)" },
      ]} />
      <SelectField label="Trade" value={side} onChange={(v) => setSide(v as Side)} options={SIDES} />
      <TextField label={`Amount of ${assetIn}${kind === "dca" ? " per fill" : ""}`} value={amount} onInput={setAmount} placeholder={side === "sell_eth" ? "0.01" : "10"} maxLength={40} />
      {kind === "limit" && (
        <TextField label={`Limit price, USDC per ETH (${limitOp === "gte" ? "at or above" : "at or below"})`} value={price} onInput={setPrice} placeholder="46000" maxLength={40} />
      )}
      {kind === "bracket" && (
        <>
          <TextField label="Stop price, USDC per ETH" value={stop} onInput={setStop} maxLength={40}
            help={side === "sell_eth" ? "Sells when ETH falls to this price." : "Sells when ETH rises to this price."} />
          <TextField label="Worst acceptable stop price" value={floor} onInput={setFloor} maxLength={40} />
          <TextField label="Take-profit price, USDC per ETH" value={target} onInput={setTarget} maxLength={40} />
        </>
      )}
      {kind === "dca" && (
        <>
          <TextField label="Hours between fills" value={hours} onInput={setHours} maxLength={6} />
          <TextField label="Number of fills" value={fills} onInput={setFills} maxLength={4} />
          <TextField label="Worst price, USDC per ETH (optional)" value={dcaFloor} onInput={setDcaFloor} maxLength={40}
            help={side === "sell_eth" ? "A fill never gets fewer USDC per ETH than this." : "A fill never pays more USDC per ETH than this."} />
        </>
      )}
      <TextField label="Expires in hours" value={kind === "dca" && !expiryTouched ? String(dcaHours) : expiryHours}
        onInput={(v) => { setExpiryTouched(true); setExpiryHours(v); }} maxLength={5} />
      <div class="row-form-actions">
        <Button type="submit" variant="pri" busy={props.busy === "create"} disabled={!!props.busy || !amount.trim()}>
          Create order
        </Button>
      </div>
    </form>
  );
}

const KIND_LABEL: Record<OrderView["kind"], string> = {
  limit: "Limit",
  stop_loss: "Stop-loss",
  take_profit: "Take-profit",
  dca: "DCA",
};

function OrderRow(props: { o: OrderView; busy: string; onCancel: () => void; onPrepare: () => void; onBudget: () => void }) {
  const o = props.o;
  const open = o.state === "armed" || o.state === "triggered";
  const cond = o.price ? ` when ETH is ${o.op === "lte" ? "at or below" : "at or above"} ${o.price} USDC` : "";
  return (
    <tr>
      <td>
        <p>
          {KIND_LABEL[o.kind]}: sell {units(o.amountIn, o.decimalsIn)} {o.assetIn} for {o.assetOut}{cond}
          {o.kind === "dca" ? `, ${o.fillsDone} of ${o.fillsTotal} fills every ${o.periodS / 3600} hours` : ""}
          {o.floor ? `, no worse than ${o.floor} USDC per ETH` : ""}
          {o.kind !== "stop_loss" && o.slippageBps ? `, allows ${o.slippageBps / 100}% slippage` : ""}
        </p>
        {o.kind === "dca" && o.state === "armed" && o.nextAtMs > 0 && (
          <p class="field-help">Next fill due {new Date(o.nextAtMs).toLocaleString()}.</p>
        )}
      </td>
      <td>
        {o.state}{o.reason ? ` (${o.reason.replace(/_/g, " ")})` : ""}{o.ocoGroup ? ", one cancels the other" : ""}. Expires {new Date(o.expiresAtMs).toLocaleString()}.
      </td>
      <td>
        <div class="row-form-actions">
          {o.state === "triggered" && (
            <Button sm variant="pri" busy={props.busy === `prepare:${o.id}`} disabled={!!props.busy} onClick={props.onPrepare}>
              Prepare fill
            </Button>
          )}
          {open && o.assetIn !== "ETH" && (
            <Button sm busy={props.busy === `budget:${o.id}`} disabled={!!props.busy} onClick={props.onBudget}>
              Approve budget once
            </Button>
          )}
          {open && (
            <Button sm busy={props.busy === `cancel:${o.id}`} disabled={!!props.busy} onClick={props.onCancel}>
              Cancel
            </Button>
          )}
        </div>
      </td>
    </tr>
  );
}

function ReviewCard(props: { review: FillReviewView; busy: string; onApprove: () => void; onClose: () => void }) {
  const r = props.review;
  return (
    <div class="card card-pad" role="region" aria-label="Fill review">
      <dl class="facts facts-compact">
        <dt>Sell</dt>
        <dd class="mono">{units(r.amountIn, r.decimalsIn)} {r.assetIn}</dd>
        <dt>Receive at least</dt>
        <dd class="mono">{units(r.minOut, r.decimalsOut)} {r.assetOut}</dd>
        <dt>Slippage allowed</dt>
        <dd>{r.slippageBps ? `${r.slippageBps / 100}%` : "0.5% (default)"}</dd>
        <dt>Simulated</dt>
        <dd class="mono">{units(r.simulatedOut, r.decimalsOut)} {r.assetOut}</dd>
        <dt>Pool fee</dt>
        <dd>{(r.poolFee / 10000).toFixed(2)}%{r.priceLimited ? ", price limited on chain" : ""}</dd>
        <dt>Max network fee</dt>
        <dd class="mono">{formatWeiETH(r.maxNetworkFeeWei)}</dd>
        <dt>Wallet calls</dt>
        <dd>{r.calls === 2 ? "Exact approval and trade, one atomic batch" : r.usesAllowance ? "One transaction: the swap, using the budget you approved" : "One transaction"}</dd>
      </dl>
      {r.warnings.map((w) => <Banner key={w} tone="warning" title={w} />)}
      <p class="field-help">Simulated at block {r.block}. This review expires at {new Date(r.expiresAtMs).toLocaleTimeString()}.</p>
      <div class="row-form-actions">
        <Button variant="pri" busy={props.busy === "approve"} disabled={!!props.busy} onClick={props.onApprove}>
          Approve in wallet
        </Button>
        <Button disabled={!!props.busy} onClick={props.onClose}>Close</Button>
      </div>
    </div>
  );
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
