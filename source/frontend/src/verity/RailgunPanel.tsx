import type { ComponentChildren } from "preact";
import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type RailgunWalletView } from "../bridge/api";
import { useStore } from "../lib/store";
import { refreshWallet, store } from "../state/app";
import { Badge, Button, Checkbox, SelectField, TextField } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { RailgunHistory, SEPOLIA_TX, shortAddr } from "../views/RailgunHistory";
import { SyncRow, syncState } from "./agent/RailgunSyncCard";
import { rpcErrorText } from "./rpcError";
import { SettingsCard } from "./SettingsCard";

/** Railgun private wallet (DA-52): creation, network settings, sync, shield, private transfer and balances. */
// The Settings screen's private wallet card.
function RailgunSection({ children }: { children: ComponentChildren }) {
  return (
    <SettingsCard id="settings-private-wallet" title="Private wallet" cls="sc-wide">
      {children}
    </SettingsCard>
  );
}

export function RailgunWallet() {
  const outcome = useStore(store, (s) => s.walletOutcome);
  const activeOperation = useStore(store, (s) => s.wallet?.activeOperation);
  const [view, setView] = useState<RailgunWalletView | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  // While a background engine runs, the panel re-reads its state every few seconds.
  const [refreshTick, setRefreshTick] = useState(0);
  // The POI field is a draft until saved; the indexer box saves when clicked, so a
  // reload of the panel never discards either.
  const [poiUrl, setPoiUrl] = useState("");
  const [poiDirty, setPoiDirty] = useState(false);
  const [shieldAsset, setShieldAsset] = useState("ETH");
  const [shieldAmount, setShieldAmount] = useState("");
  const [sendAsset, setSendAsset] = useState("WETH");
  const [sendAmount, setSendAmount] = useState("");
  const [recipient, setRecipient] = useState("");

  useEffect(() => {
    let active = true;
    desktopAPI.getRailgunWallet().then((next) => {
      if (!active) return;
      setView(next);
      if (!poiDirty) setPoiUrl(next.settings?.poiUrl ?? "");
    }).catch(() => { if (active) setView(null); });
    return () => { active = false; };
  }, [outcome?.operationId, outcome?.status, activeOperation?.operationId, refreshTick]);

  const enginePresent = !!view?.engine;
  // A shield or transfer being built is read every 2 s, so its progress shows live; the
  // panel otherwise re-reads every 5 s while an engine runs. Go refuses a new one while
  // one is built or waits for the wallet, so the buttons wait too.
  const building = view?.operation?.state === "running";
  const blocking = building || view?.operation?.state === "waiting_wallet";
  useEffect(() => {
    if (!enginePresent && !building) return;
    const id = window.setInterval(() => setRefreshTick((t) => t + 1), building ? 2000 : 5000);
    return () => window.clearInterval(id);
  }, [enginePresent, building]);

  if (!view?.supported) return null;
  const sync = syncState(view, false);
  // Go keeps the operation, so this holds after leaving the page and coming back.
  const operating = !!activeOperation || !!busy || blocking;
  const assets = view.shieldAssets?.length ? view.shieldAssets : ["ETH"];
  const sendAssets = view.transferAssets?.length ? view.transferAssets : ["WETH"];
  const transferReady = !!view.settings?.poiUrl && !!view.settings?.indexerEnabled;

  async function run(action: string, effect: () => Promise<void>) {
    setBusy(action);
    setError("");
    setStatus("");
    try {
      await effect();
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy("");
    }
  }
  async function wallet(action: string, call: () => Promise<RailgunWalletView>) {
    await run(action, async () => { setView(await call()); });
  }
  async function operation(action: string, call: () => Promise<{ operation?: unknown; background?: boolean }>, next: string) {
    await run(action, async () => {
      store.set({ walletOutcome: null });
      const res = await call();
      if (res.background) {
        setStatus("Syncing in the background. The balance updates here when it finishes.");
        setRefreshTick((t) => t + 1);
        return;
      }
      setStatus(next);
      await refreshWallet();
    });
  }
  async function saveSettings(next: { poiUrl: string; indexerEnabled: boolean }, message: string) {
    await run("settings", async () => {
      const saved = await desktopAPI.setRailgunSettings(next);
      setView((v) => (v ? { ...v, settings: saved } : v));
      if (next.poiUrl === poiUrl) setPoiDirty(false);
      setStatus(message);
    });
  }
  const savedPoi = view.settings?.poiUrl ?? "";
  const indexerOn = !!view.settings?.indexerEnabled;

  if (!view.enabled) {
    return (
<RailgunSection>
      <div class="row-form">
        <p class="field-help">Private payments (Railgun, Sepolia) are off.</p>
        <p class="field-help">Turn them on to keep a private balance, shield tokens into it and send private transfers. While on, a hidden engine keeps the balance synced while Verity is open.</p>
        <div class="row-form-actions">
          <Button size="sm" busy={busy === "enable"} disabled={!!busy} onClick={() => void wallet("enable", () => desktopAPI.setRailgunEnabled({ enabled: true }))}>
            Turn on private payments
          </Button>
        </div>
        {error && <Banner tone="error" title={error} live />}
      </div>
    </RailgunSection>
);
  }

  return (
<RailgunSection>
    <div class="row-form">
      <p class="field-help">Private wallet (Railgun, Sepolia)</p>
      {!view.exists ? (
        <div class="row-form-actions">
          <Button size="sm" busy={busy === "create"} disabled={operating} onClick={() => void wallet("create", () => desktopAPI.createRailgunWallet())}>
            Create private wallet
          </Button>
          <Button size="sm" variant="quiet" busy={busy === "disable"} disabled={operating} onClick={() => void wallet("disable", () => desktopAPI.setRailgunEnabled({ enabled: false }))}>
            Turn off private payments
          </Button>
        </div>
      ) : (
        <>
          <p class="field-help">{view.backedUp ? "Recovery phrase backed up." : "Recovery phrase not confirmed as backed up."}</p>
          {view.zkAddress && <p class="address mono">{view.zkAddress}</p>}
          {view.synced && !view.scanComplete && (
            <p class="field-help">
              The first full scan of Railgun's history has not finished yet
              {view.scanPercent >= 0 ? ` (the last sync reached ${view.scanPercent}% of what was left)` : ""}.
              Each sync continues where the last one stopped. Balances appear when it finishes.
              {!view.settings?.indexerEnabled && " Turning on the Railgun indexer below makes it finish in minutes instead of hours."}
            </p>
          )}
          {view.synced && view.scanComplete ? (
            <>
              <p class="field-help">
                {view.syncedAtMs ? `Last complete scan ${new Date(view.syncedAtMs).toLocaleString()}.` : ""}
                {" "}Balances come from that scan. Shields and transfers made here update them when they are mined.
              </p>
              {!!view.lastAttemptMs && view.scanPercent >= 0 && view.scanPercent < 100 && view.lastAttemptMs > (view.syncedAtMs ?? 0) && (
                <p class="field-help" role="status">
                  The sync at {new Date(view.lastAttemptMs).toLocaleTimeString()} stopped at {view.scanPercent}% before it finished,
                  so these balances may be out of date. Sync again to continue.
                </p>
              )}
              {view.balances && view.balances.length > 0 && (
                <ul>
                  {view.balances.map((b) => (
                    <li key={b.asset}>
                      <p>{b.total} {b.asset}{b.spendable !== b.total ? `, ${b.spendable} spendable` : ""}</p>
                    </li>
                  ))}
                </ul>
              )}
            </>
          ) : !view.synced ? (
            <p class="field-help">Sync once to load the private address and balances. The first sync scans Railgun events on Sepolia and can take a long time.</p>
          ) : null}
          {sync && <SyncRow state={sync} />}
          {view.engine && !view.engine.syncing && (
            <p class="field-help" role="status">
              {!view.engine.running
                ? "Background sync is starting."
                : `Background sync on${view.engine.lastSyncMs ? `, last finished ${new Date(view.engine.lastSyncMs).toLocaleTimeString()}` : ""}. It runs every 5 minutes while Verity is open.`}
            </p>
          )}
          {view.scanComplete && <RailgunHistory disabled={operating} />}
          <div class="row-form-actions">
            <Button size="sm" busy={busy === "sync"} disabled={operating}
              onClick={() => void operation("sync", () => desktopAPI.railgunSync(), "The sync runs in the browser page. Keep it open until it reports back.")}>
              Sync private wallet
            </Button>
            <Button size="sm" variant="quiet" busy={busy === "phrase"} disabled={operating} onClick={() => void wallet("phrase", () => desktopAPI.showRailgunRecoveryPhrase())}>
              Show recovery phrase
            </Button>
            <Button size="sm" variant="quiet" busy={busy === "disable"} disabled={operating} onClick={() => void wallet("disable", () => desktopAPI.setRailgunEnabled({ enabled: false }))}>
              Turn off private payments
            </Button>
          </div>

          {view.synced && (
            <form class="row-form" onSubmit={(event) => {
              event.preventDefault();
              if (shieldAmount.trim() && !operating) {
                void operation("shield", () => desktopAPI.railgunShield({ asset: shieldAsset, amount: shieldAmount }),
                  "Verity checks the shield transaction and asks you before your wallet opens.");
              }
            }}>
              <SelectField label="Shield asset" value={shieldAsset} onChange={setShieldAsset}
                options={assets.map((a) => ({ value: a, label: a }))} />
              <TextField label="Amount to shield" value={shieldAmount} onInput={setShieldAmount} placeholder="0.01" maxLength={78}
                help="Shielding is public on chain: your address, the token and the amount. Railgun keeps a 0.25% fee." />
              <div class="row-form-actions">
                <Button type="submit" busy={busy === "shield"} disabled={!shieldAmount.trim() || operating}>Shield</Button>
              </div>
            </form>
          )}

          {view.synced && (
            transferReady ? (
              <form class="row-form" onSubmit={(event) => {
                event.preventDefault();
                if (sendAmount.trim() && recipient.trim() && !operating) {
                  void operation("transfer", () => desktopAPI.railgunTransfer({ asset: sendAsset, amount: sendAmount, recipient: recipient.trim() }),
                    "The page builds a zero-knowledge proof, which can take a minute. Verity asks you before your wallet opens.");
                }
              }}>
                <SelectField label="Private asset" value={sendAsset} onChange={setSendAsset}
                  options={sendAssets.map((a) => ({ value: a, label: a }))} />
                <TextField label="Amount" value={sendAmount} onInput={setSendAmount} placeholder="0.01" maxLength={78} />
                <TextField label="Recipient 0zk address" value={recipient} onInput={setRecipient} placeholder="0zk1…" mono maxLength={160}
                  help="The amount, token and recipient stay hidden on chain. Your public address pays the network fee." />
                <div class="row-form-actions">
                  <Button type="submit" busy={busy === "transfer"} disabled={!sendAmount.trim() || !recipient.trim() || operating}>Send privately</Button>
                </div>
              </form>
            ) : (
              <p class="field-help">Private transfers need a Proof of Innocence aggregator and the Railgun indexer. Set both below.</p>
            )
          )}

          <Checkbox label="Use the Railgun indexer" checked={indexerOn} disabled={operating}
            onChange={(on) => void saveSettings({ poiUrl: savedPoi, indexerEnabled: on }, on ? "Railgun indexer turned on." : "Railgun indexer turned off.")}
            description="rail-squid.squids.live serves public Railgun events for fast sync. Private transfers need it. Saved when you click; Verity asks you to confirm." />
          <form class="row-form" onSubmit={(event) => {
            event.preventDefault();
            if (!operating && poiDirty) void saveSettings({ poiUrl: poiUrl.trim(), indexerEnabled: indexerOn }, "Proof of Innocence aggregator saved.");
          }}>
            <TextField label="Proof of Innocence aggregator URL" value={poiUrl} onInput={(v) => { setPoiUrl(v); setPoiDirty(true); }} placeholder="https://…" mono maxLength={512}
              help={poiDirty ? "Not saved yet." : "Railgun needs Proof of Innocence for private transfers. No aggregator is set by default."} />
            <div class="row-form-actions">
              <Button type="submit" size="sm" variant="quiet" busy={busy === "settings"} disabled={operating || !poiDirty}>Save aggregator</Button>
            </div>
          </form>
        </>
      )}
      {view.operation && <RailgunOperationBanner op={view.operation} engineDetail={view.engine?.detail} />}
      {view.others?.map((op) => <RailgunOperationBanner key={op.startedAtMs + op.kind} op={op} engineDetail={undefined} />)}
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
    </div>
  </RailgunSection>
);
}

// The running private shield or transfer (or how the last one ended), as Go keeps it.
function RailgunOperationBanner({ op, engineDetail }: { op: NonNullable<RailgunWalletView["operation"]>; engineDetail: string | undefined }) {
  const what = `${op.kind === "transfer" ? "Private transfer" : "Shield"}${op.amount ? ` of ${op.amount} ${op.asset ?? ""}` : ""}`;
  const since = new Date(op.startedAtMs).toLocaleTimeString();
  if (op.state === "running") {
    const mins = Math.max(0, Math.floor((Date.now() - op.startedAtMs) / 60000));
    return (
      <p class="field-help" role="status">
        <Badge tone="accent">In progress</Badge> {what}, started {since} ({mins} min). {engineDetail || "Building the transaction..."} Keep Verity open; the
        proof can take several minutes. A dialog and then your wallet ask you to confirm.
      </p>
    );
  }
  if (op.state === "waiting_wallet") {
    return (
      <p class="field-help" role="status">
        <Badge tone="success">Ready to sign</Badge> {what}: {op.message}
      </p>
    );
  }
  const tracked = RAILGUN_TRACKED[op.state];
  if (tracked) {
    const block = op.blockNumber ? ` Block ${op.blockNumber}.` : "";
    return (
      <p class="field-help" role="status">
        <Badge tone={tracked.tone}>{tracked.label}</Badge> {what}, started {since}: {op.message}
        {block}
        {op.state !== "done" && !op.endedAtMs && " Verity keeps checking while it is open."}
        {op.txHash && (
          <>
            {" "}
            <Button size="sm" variant="quiet" onClick={() => void desktopAPI.openExternalLink({ url: SEPOLIA_TX + op.txHash }).catch(() => undefined)}>
              View {shortAddr(op.txHash)} on Etherscan
            </Button>
          </>
        )}
      </p>
    );
  }
  return (
    <p class="field-help" role="status">
      <Badge tone="warning">Not sent</Badge> {what}, started {since}: {op.message}
    </p>
  );
}

// The states after the wallet answered, as Go follows them on chain.
const RAILGUN_TRACKED: Partial<Record<NonNullable<RailgunWalletView["operation"]>["state"], { label: string; tone: "accent" | "success" | "warning" }>> = {
  sent: { label: "Sent", tone: "accent" },
  mined: { label: "Mined, checking", tone: "accent" },
  done: { label: "Done", tone: "success" },
  reverted: { label: "Reverted", tone: "warning" },
  unknown: { label: "Not mined", tone: "warning" },
};
