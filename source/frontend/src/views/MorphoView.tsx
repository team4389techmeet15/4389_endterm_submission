import { useEffect, useState } from "preact/hooks";
import {
  desktopAPI,
  subscribeNotices,
  type MorphoActionRow,
  type MorphoLiquidationCandidate,
  type MorphoMarketView,
  type MorphoVaultView,
  type MorphoView as MorphoState,
} from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { useStore } from "../lib/store";
import { store } from "../state/app";
import { Badge, Checkbox, InfoTip, SelectField, Skeleton, TextField } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

// Morpho on Ethereum Sepolia (DA-100). Go reads every number at one block, and validates,
// simulates, reviews natively, and opens the browser wallet for every action. This view
// collects input and shows state; it never builds a transaction.

const MARKET_ACTIONS = [
  { value: "supply", label: "Lend" },
  { value: "withdraw", label: "Withdraw what I lent" },
  { value: "collateral_supply", label: "Add WETH collateral" },
  { value: "collateral_withdraw", label: "Remove WETH collateral" },
  { value: "borrow", label: "Borrow" },
  { value: "repay", label: "Repay" },
];
const VAULT_ACTIONS = [
  { value: "vault_deposit", label: "Deposit" },
  { value: "vault_withdraw", label: "Withdraw" },
];
const TAKES_ALL = new Set(["withdraw", "collateral_withdraw", "repay", "vault_withdraw"]);
const STATUS: Record<string, string> = {
  awaiting_wallet: "waiting for the wallet",
  submitted: "submitted",
  confirmed: "confirmed",
  reverted: "reverted",
  transaction_mismatch: "not matched to the review",
};

const zero = (s: string | undefined) => !s || /^0*\.?0*$/.test(s);

export function MorphoView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  return <section aria-label="Morpho">{wallet?.address ? (
    <MorphoBody key={`${wallet.address}|${activeRPC ?? ""}`} />
  ) : (
    <Panel title="Morpho">
      <MorphoIntro />
      <p class="field-help">Connect a browser wallet on Ethereum Sepolia to use Morpho.</p>
    </Panel>
  )}</section>;
}

function MorphoIntro() {
  return (
    <InfoTip label="Morpho">
      Morpho vaults and Morpho Blue markets on Ethereum Sepolia: earn, lend, borrow against WETH, create markets and your own vault. Every action shows a
      review and opens your browser wallet; Access Layer never signs.
    </InfoTip>
  );
}

function MorphoBody() {
  const [state, setState] = useState<MorphoState>();
  const [history, setHistory] = useState<MorphoActionRow[]>([]);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [refresh, setRefresh] = useState(0);

  useEffect(() => {
    let active = true;
    setLoading(true);
    Promise.all([desktopAPI.getMorpho(), desktopAPI.getMorphoHistory()])
      .then(([st, h]) => {
        if (!active) return;
        setState(st);
        setHistory(h);
        setError("");
      })
      .catch((err: unknown) => {
        if (active) setError(describeThrown(err).title);
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [refresh]);

  useEffect(
    () =>
      subscribeNotices((n) => {
        if (n.kind === "wallet.result") setRefresh((x) => x + 1);
      }),
    []
  );

  const reload = () => setRefresh((x) => x + 1);
  return (
    <>
      <Panel title="Morpho" tools={<Button sm busy={loading} onClick={reload}>Refresh</Button>}>
        <MorphoIntro />
        <span class="field-help">
          {loading ? "Reading Morpho on Ethereum Sepolia (about 10 seconds)…" : state ? `Read at block ${state.block}.` : ""}
        </span>
      </Panel>
      {error && (
        <Banner tone="error" title="Morpho could not be read" live>
          {error}
        </Banner>
      )}
      {!state && loading && (
        <Panel>
          <Skeleton lines={6} />
        </Panel>
      )}
      {state && (
        <>
          <Positions state={state} />
          <ActCard state={state} onDone={reload} />
          <VaultsCard vaults={state.vaults} />
          <MarketsCard markets={state.markets} />
          <CreateCard state={state} onDone={reload} />
          <ManageCard vaults={state.vaults.filter((v) => v.own)} markets={state.markets} onDone={reload} />
          <LiquidationsCard onDone={reload} />
          <HistoryCard rows={history} />
        </>
      )}
    </>
  );
}

function Positions({ state }: { state: MorphoState }) {
  const markets = state.markets.filter((m) => !zero(m.supplied) || !zero(m.borrowed) || !zero(m.collateral));
  const vaults = state.vaults.filter((v) => v.shares !== "0" && !zero(v.value));
  return (
    <Panel title="Your positions">
      {markets.length === 0 && vaults.length === 0 && <p class="field-help">You have no Morpho positions yet. Lend, deposit, or borrow below.</p>}
      {markets.length > 0 && (
        <Table columns={[{ label: "Market" }, { label: "Lent" }, { label: "Collateral" }, { label: "Borrowed" }, { label: "You earn" }, { label: "You pay" }, { label: "Health" }, { label: "Liquidation at" }]}>
              {markets.map((m) => (
                <tr key={m.key}>
                  <td>{m.key}</td>
                  <td>
                    {m.supplied} {m.loanAsset}
                  </td>
                  <td>
                    {m.collateral} {m.collateralAsset}
                  </td>
                  <td>
                    {m.borrowed} {m.loanAsset}
                  </td>
                  <td>{zero(m.supplied) ? "–" : `${m.supplyApyPct}% / year`}</td>
                  <td>{zero(m.borrowed) ? "–" : `${m.borrowApyPct}% / year`}</td>
                  <td>
                    {m.healthFactor ? (
                      <Badge tone={Number(m.healthFactor) < 1.2 ? "danger" : "neutral"}>{Number(m.healthFactor).toFixed(2)}</Badge>
                    ) : (
                      "no debt"
                    )}
                  </td>
                  <td>{m.liquidationPrice ? `${m.liquidationPrice} ${m.loanAsset} per WETH` : "–"}</td>
                </tr>
              ))}
            </Table>
      )}
      {vaults.length > 0 && (
        <ul class="morpho-list">
          {vaults.map((v) => (
            <li key={v.key}>
              Vault {v.name}: {v.value} {v.asset}, withdrawable now {v.canWithdraw} {v.asset}
            </li>
          ))}
        </ul>
      )}
    </Panel>
  );
}

function useRun(onDone: () => void) {
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [failed, setFailed] = useState(false);
  async function run(fn: () => Promise<{ matchingCode: string }>) {
    setBusy(true);
    setMessage("");
    try {
      const op = await fn();
      setFailed(false);
      setMessage(`Opened your browser wallet. Check that it shows matching code ${op.matchingCode}, then confirm there.`);
      onDone();
    } catch (err) {
      setFailed(true);
      const copy = describeThrown(err);
      setMessage(copy.detail ? `${copy.title} ${copy.detail}` : copy.title);
    } finally {
      setBusy(false);
    }
  }
  const note = message ? (
    <p role="status" class={failed ? "morpho-error" : "field-help"}>
      {message}
    </p>
  ) : null;
  return { busy, run, note };
}

function ActCard({ state, onDone }: { state: MorphoState; onDone: () => void }) {
  const [action, setAction] = useState("supply");
  const [target, setTarget] = useState(state.markets[0]?.key ?? "");
  const [amount, setAmount] = useState("");
  const [all, setAll] = useState(false);
  const { busy, run, note } = useRun(onDone);
  const isVault = action.startsWith("vault_");
  const targets = isVault
    ? state.vaults.map((v) => ({ value: v.key, label: `${v.name}${v.version === 2 ? " (V2)" : ""}${v.own ? " (yours)" : ""}` }))
    : state.markets.map((m) => ({ value: m.key, label: `${m.key} (${m.lltvPct}% LLTV)` }));
  const asset = isVault
    ? state.vaults.find((v) => v.key === target)?.asset ?? "USDC"
    : action.startsWith("collateral_")
      ? "WETH"
      : state.markets.find((m) => m.key === target)?.loanAsset ?? "USDC";
  return (
    <Panel title="Earn, lend, and borrow">
      <div class="morpho-form">
        <SelectField
          label="Action"
          value={action}
          options={[...MARKET_ACTIONS, ...VAULT_ACTIONS]}
          onChange={(v) => {
            setAction(v);
            setAll(false);
            setTarget(v.startsWith("vault_") ? state.vaults[0]?.key ?? "" : state.markets[0]?.key ?? "");
          }}
        />
        <SelectField label={isVault ? "Vault" : "Market"} value={target} options={targets} onChange={setTarget} />
        <TextField label={`Amount (${asset})`} value={amount} onInput={setAmount} disabled={all} placeholder="0.0" />
        {TAKES_ALL.has(action) && <Checkbox label="Everything" checked={all} onChange={setAll} />}
      </div>
      <Button
        busy={busy}
        disabled={!target || (!all && !amount.trim())}
        onClick={() => void run(() => desktopAPI.requestMorphoAction({ action, target, amount: all ? "" : amount.trim(), all }))}
      >
        Review
      </Button>
      <p class="field-help">A borrow or collateral removal is offered only if your health factor stays at 1.10 or more. WETH collateral is wrapped from ETH when needed.</p>
      {note}
    </Panel>
  );
}

function VaultsCard({ vaults }: { vaults: MorphoVaultView[] }) {
  return (
    <Panel title="Vaults">
      <Table columns={[{ label: "Vault" }, { label: "Deposited" }, { label: "APY" }, { label: "Fee" }, { label: "Timelock" }, { label: "You hold" }]}>
            {vaults.map((v) => (
              <tr key={v.key}>
                <td>
                  {v.name} {v.version === 2 && <Badge>V2</Badge>} {v.own && <Badge tone="warning">yours</Badge>}
                  <div class="morpho-sub">{v.key}</div>
                </td>
                <td>
                  {v.totalAssets} {v.asset}
                </td>
                <td>{v.version === 2 ? "not estimated" : `${v.apyPct}%`}</td>
                <td>{v.feePct}%</td>
                <td>{v.timelockSec === 0 ? "none" : `${Math.round(v.timelockSec / 3600)} h`}</td>
                <td>{zero(v.value) ? "–" : `${v.value} ${v.asset}`}</td>
              </tr>
            ))}
          </Table>
    </Panel>
  );
}

function MarketsCard({ markets }: { markets: MorphoMarketView[] }) {
  return (
    <Panel title="Markets">
      <p class="field-help">Lenders earn the supply APY; borrowers pay the borrow APY. Both follow how much of the market is borrowed.</p>
      <Table columns={[{ label: "Market" }, { label: "LLTV" }, { label: "Available" }, { label: "Utilization" }, { label: "Supply APY" }, { label: "Borrow APY" }, { label: "WETH price" }]}>
            {markets.map((m) => (
              <tr key={m.key}>
                <td>{m.key}</td>
                <td>{m.lltvPct}%</td>
                <td>
                  {m.liquidity} {m.loanAsset}
                </td>
                <td>{m.utilizationPct}%</td>
                <td>{m.supplyApyPct}%</td>
                <td>{m.borrowApyPct}%</td>
                <td>{m.oraclePrice}</td>
              </tr>
            ))}
          </Table>
    </Panel>
  );
}

function CreateCard({ state, onDone }: { state: MorphoState; onDone: () => void }) {
  const [market, setMarket] = useState("");
  const [name, setName] = useState("");
  const [asset, setAsset] = useState("USDC");
  const createMarket = useRun(onDone);
  const createVault = useRun(onDone);
  const creatable = state.creatable ?? [];
  return (
    <Panel title="Create">
      {creatable.length > 0 && (
        <>
          <div class="morpho-form">
            <SelectField
              label="New market"
              value={market}
              options={[{ value: "", label: "Choose a market" }, ...creatable.map((k) => ({ value: k, label: k }))]}
              onChange={setMarket}
            />
          </div>
          <Button busy={createMarket.busy} disabled={!market} onClick={() => void createMarket.run(() => desktopAPI.requestMorphoManage({ action: "create_market", market }))}>
            Create market
          </Button>
          {createMarket.note}
        </>
      )}
      <div class="morpho-form">
        <SelectField
          label="Vault asset"
          value={asset}
          options={[
            { value: "USDC", label: "USDC" },
            { value: "Aave USDC", label: "Aave USDC" },
            { value: "WETH", label: "WETH" },
          ]}
          onChange={setAsset}
        />
        <TextField label="Vault name" value={name} onInput={setName} maxLength={48} placeholder="My Vault" />
      </div>
      <Button busy={createVault.busy} disabled={!name.trim()} onClick={() => void createVault.run(() => desktopAPI.requestMorphoManage({ action: "create_vault", asset, name: name.trim() }))}>
        Create vault
      </Button>
      <p class="field-help">Creating a vault costs about 31 million gas on Sepolia. It appears under "yours" about two blocks after it is confirmed.</p>
      {createVault.note}
    </Panel>
  );
}

function ManageCard({ vaults, markets, onDone }: { vaults: MorphoVaultView[]; markets: MorphoMarketView[]; onDone: () => void }) {
  const [vault, setVault] = useState(vaults[0]?.key ?? "");
  const [action, setAction] = useState("vault_cap");
  const [market, setMarket] = useState(markets[0]?.key ?? "");
  const [toMarket, setToMarket] = useState(markets[1]?.key ?? "");
  const [amount, setAmount] = useState("");
  const [newName, setNewName] = useState("");
  const [newSymbol, setNewSymbol] = useState("");
  const { busy, run, note } = useRun(onDone);
  if (vaults.length === 0) return null;
  const rename = action === "vault_rename";
  const v = vaults.find((x) => x.key === vault) ?? vaults[0];
  const marketOptions = markets.filter((m) => m.loanAsset === v?.asset).map((m) => ({ value: m.key, label: m.key }));
  return (
    <Panel title="Manage your vault">
      {v?.allocations && v.allocations.length > 0 && (
        <ul class="morpho-list">
          {v.allocations.map((a) => (
            <li key={a.market}>
              {a.market}: cap {a.cap}, supplied {a.supplied}
              {a.inQueue ? ", receives deposits" : ""}
              {a.pendingCap ? `, pending cap ${a.pendingCap}` : ""}
            </li>
          ))}
        </ul>
      )}
      <div class="morpho-form">
        <SelectField label="Vault" value={vault} options={vaults.map((x) => ({ value: x.key, label: x.name }))} onChange={setVault} />
        <SelectField
          label="Change"
          value={action}
          options={[
            { value: "vault_cap", label: "Set a market's cap" },
            { value: "vault_accept_cap", label: "Accept a pending cap" },
            { value: "vault_reallocate", label: "Move money between markets" },
            { value: "vault_fee", label: "Set the fee (%)" },
            { value: "vault_rename", label: "Rename the vault" },
          ]}
          onChange={setAction}
        />
        {rename && <TextField label="New name" value={newName} onInput={setNewName} />}
        {rename && <TextField label="New symbol (optional)" value={newSymbol} onInput={setNewSymbol} />}
        {action !== "vault_fee" && !rename && <SelectField label={action === "vault_reallocate" ? "From market" : "Market"} value={market} options={marketOptions} onChange={setMarket} />}
        {action === "vault_reallocate" && <SelectField label="To market" value={toMarket} options={marketOptions} onChange={setToMarket} />}
        {action !== "vault_accept_cap" && !rename && <TextField label={action === "vault_fee" ? "Fee (%)" : `Amount (${v?.asset ?? ""})`} value={amount} onInput={setAmount} />}
      </div>
      <Button
        busy={busy}
        disabled={rename && !newName.trim() && !newSymbol.trim()}
        onClick={() => void run(() => desktopAPI.requestMorphoManage(rename
          ? { action, vault, name: newName.trim(), symbol: newSymbol.trim() }
          : { action, vault, market, toMarket, amount: amount.trim() }))}
      >
        Review
      </Button>
      {note}
    </Panel>
  );
}

function LiquidationsCard({ onDone }: { onDone: () => void }) {
  const [list, setList] = useState<MorphoLiquidationCandidate[] | null>(null);
  const [scanning, setScanning] = useState(false);
  const [scanError, setScanError] = useState("");
  const { busy, run, note } = useRun(onDone);
  async function scan() {
    setScanning(true);
    setScanError("");
    try {
      setList(await desktopAPI.getMorphoLiquidations());
    } catch (err) {
      setScanError(describeThrown(err).title);
    } finally {
      setScanning(false);
    }
  }
  return (
    <Panel title="Liquidations">
      <Button sm busy={scanning} onClick={() => void scan()}>
        Find borrowers
      </Button>
      {scanError && <p class="morpho-error">{scanError}</p>}
      {list && list.length === 0 && <p class="field-help">No open borrow positions were found in recent Borrow events.</p>}
      {list && list.length > 0 && (
        <ul class="morpho-list">
          {list.slice(0, 15).map((c) => (
            <li key={`${c.market}|${c.borrower}`}>
              <span class="mono">{c.borrower}</span> on {c.market}: borrowed {c.borrowed}, health {c.healthFactor}{" "}
              {c.liquidatable ? (
                <Button sm busy={busy} onClick={() => void run(() => desktopAPI.requestMorphoManage({ action: "liquidate", market: c.market, borrower: c.borrower }))}>
                  Liquidate
                </Button>
              ) : (
                <Badge>healthy</Badge>
              )}
            </li>
          ))}
        </ul>
      )}
      {note}
    </Panel>
  );
}

function HistoryCard({ rows }: { rows: MorphoActionRow[] }) {
  return (
    <Panel title="History">
      {rows.length === 0 && <p class="field-help">No Morpho actions yet.</p>}
      <ul class="morpho-list">
        {rows.slice(0, 12).map((r) => (
          <li key={r.operation}>
            {r.action.replace(/_/g, " ")} on {r.targetKey}: {STATUS[r.status] ?? "did not complete"}
            {r.hash && <span class="morpho-sub mono"> {r.hash.slice(0, 18)}…</span>}
          </li>
        ))}
      </ul>
    </Panel>
  );
}
