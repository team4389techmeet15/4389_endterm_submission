import { useEffect, useState } from "preact/hooks";
import { bridgeMode, desktopAPI, subscribeNotices } from "./bridge/api";
import { describeThrown } from "./lib/errors";
import { chainName, supportedChains } from "./lib/format";
import { useStore } from "./lib/store";
import { hasMod } from "./lib/keys";
import {
  activeConversationId,
  boot,
  navigate,
  newConversation,
  openSettings,
  refreshSettings,
  refreshWallet,
  setPickerOpen,
  startNoticeListener,
  stopGeneration,
  store,
} from "./state/app";
import { Button, Spinner } from "./ui/controls";
import { Banner, EmptyState, PendingNote } from "./ui/feedback";
import { IconDatabase, IconLock, IconWarning } from "./ui/icons";
import { togglePalette } from "./verity/CommandPalette";
import { AuthGate } from "./verity/ConnectCard";
import { Shell } from "./verity/Shell";
import { Toasts } from "./verity/Toasts";
import { useMobileLayout, useMobileViewport } from "./verity/useMobileLayout";
import { MobileBoot } from "./verity/MobileBoot";
import { IncomingPaymentLinks } from "./verity/IncomingPaymentLinks";

export function App() {
  const mobile = useMobileLayout();
  useMobileViewport();
  const bootState = useStore(store, (s) => s.boot);
  const bootError = useStore(store, (s) => s.bootError);
  const bootCode = useStore(store, (s) => s.bootCode);
  const route = useStore(store, (s) => s.route);
  const authLeaving = useStore(store, (s) => s.authLeaving);

  useEffect(() => subscribeNotices((n) => {
    const id = (n.payload as { orderId?: unknown } | undefined)?.orderId;
    if (n.kind === "trade.triggered" && typeof id === "string") {
      store.set({ readyOrder: { id, review: false } });
    }
  }), []);

  useEffect(() => {
    startNoticeListener();
    if (bridgeMode() !== "none") {
      void boot();
    }
  }, []);

  useEffect(() => {
    function onKey(e: KeyboardEvent): void {
      const view = store.get().route.view;
      if (e.defaultPrevented || store.get().boot !== "ready" || view === "setup" || view === "connect") {
        return;
      }
      const key = e.key.toLowerCase();
      if (hasMod(e) && !e.shiftKey && !e.altKey) {
        if (key === "n") {
          e.preventDefault();
          void newConversation();
        } else if (key === ",") {
          e.preventDefault();
          navigate({ view: "settings" });
        } else if (key === "k") {
          e.preventDefault();
          togglePalette();
        }
        return;
      }
      if (e.key === "Escape" && !e.defaultPrevented && !store.get().pickerOpen) {
        const id = activeConversationId();
        const conv = id ? store.get().conversations.find((c) => c.id === id) : undefined;
        if (conv?.activeTurn) {
          e.preventDefault();
          void stopGeneration(conv.id);
        }
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  if (bridgeMode() === "none") {
    return (
      <main class="boot-screen">
        <EmptyState icon={<IconWarning size={28} />} title="Desktop bridge unavailable">
          <p>This page only works inside the Verity app.</p>
        </EmptyState>
      </main>
    );
  }

  if (bootState === "loading" && !mobile) {
    return (
      <main class="boot-screen" aria-busy="true">
        <Spinner size={20} label="Loading Verity" />
      </main>
    );
  }

  if (bootState === "failed" && bootCode === "storage_unavailable") {
    return (
      <main class="boot-screen">
        <div class="fatal">
          <div class="fatal-icon" aria-hidden="true">
            <IconDatabase size={26} />
          </div>
          <h1 class="fatal-title">Verity cannot open its local data</h1>
          <p class="fatal-text">{bootError?.detail || "The local database could not be opened."}</p>
          <p class="fatal-text fatal-subtle">
            Nothing was changed or deleted. Chat, settings and the wallet stay unavailable until the data opens. If
            a newer version of Verity saved this data, open that version instead.
          </p>
          <div class="fatal-actions">
            <Button variant="primary" onClick={() => void boot()}>
              Try again
            </Button>
          </div>
        </div>
      </main>
    );
  }

  if (bootState === "failed") {
    return (
      <main class="boot-screen">
        <EmptyState
          icon={<IconWarning size={28} />}
          title="Verity could not load its data"
          actions={
            <Button variant="primary" onClick={() => void boot()}>
              Try again
            </Button>
          }
        >
          <p>{bootError?.title}</p>
          {bootError?.detail && <p>{bootError.detail}</p>}
        </EmptyState>
      </main>
    );
  }

  // The connect card keeps one slot, so it stays mounted while its exit plays over the app that opened under it.
  const gate = route.view === "setup" || route.view === "connect";
  return (
    <>
      {mobile && <MobileBoot loading={bootState === "loading"} />}
      {bootState === "ready" && <>
        <IncomingPaymentLinks />
        {!gate && <Shell strips={<><KeychainStrip /><NetworkMismatchStrip /><AutopayStrip /><OrderReadyStrip /></>} />}
        {(gate || authLeaving) && <AuthGate />}
        {gate && <Toasts />}
      </>}
    </>
  );
}

// NetworkMismatchStrip warns on every screen when the browser wallet and the app use
// different networks, because balances, payments and grants then fail, and offers to
// switch either side.
function NetworkMismatchStrip() {
  const wallet = useStore(store, (s) => s.wallet);
  const rpcs = useStore(store, (s) => s.settings?.rpcs);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const walletChain = wallet?.source === "bridge" ? wallet.reportedChainId : undefined;
  const active = rpcs?.find((r) => r.isActive);
  if (!wallet || walletChain === undefined || !active || active.chainId === walletChain) {
    return null;
  }
  const saved = rpcs?.find((r) => r.chainId === walletChain);
  const supported = supportedChains.some((c) => c.id === walletChain);
  async function act(what: string, call: () => Promise<unknown>): Promise<void> {
    setBusy(what);
    setError("");
    try {
      await call();
      await Promise.all([refreshWallet(), refreshSettings()]);
    } catch (err) {
      setError(describeThrown(err).title);
    } finally {
      setBusy("");
    }
  }
  const walletBusy = !wallet.bridgeAvailable || !!wallet.activeOperation;
  return (
    <div class="strip">
      <Banner
        tone="warning"
        icon={<IconWarning />}
        title="Your wallet and the app use different networks"
        live
        actions={
          <>
            <Button size="sm" variant="primary" busy={busy === "wallet"} disabled={!!busy || walletBusy}
              onClick={() => void act("wallet", () => desktopAPI.switchWalletNetwork({ chainId: active.chainId }))}>
              Switch wallet to {chainName(active.chainId)}
            </Button>
            {supported && saved && (
              <Button size="sm" busy={busy === "app"} disabled={!!busy}
                onClick={() => void act("app", () => desktopAPI.setActiveRPC({ profileId: saved.id }))}>
                Use {chainName(walletChain)} in the app
              </Button>
            )}
            {supported && !saved && (
              <Button size="sm" onClick={() => openSettings("network")}>
                Add {chainName(walletChain)} network
              </Button>
            )}
          </>
        }
      >
        Your wallet is on {chainName(walletChain)}, and the app uses {chainName(active.chainId)}. Balances, payments and
        grants need both on the same network.
        {error && <> {error}</>}
      </Banner>
    </div>
  );
}

function AutopayStrip() {
  const autopay = useStore(store, (s) => s.autopay);
  if (!autopay.running) {
    return null;
  }
  const what = autopay.count > 1 ? `${autopay.count} scheduled grant payments` : "a scheduled grant payment";
  return (
    <div class="strip">
      <PendingNote>Autopay is checking and sending {what}. Payment reviews wait until it finishes.</PendingNote>
    </div>
  );
}

function OrderReadyStrip() {
  const ready = useStore(store, (s) => s.readyOrder);
  if (!ready || ready.review) {
    return null;
  }
  return (
    <div class="strip">
      <Banner
        tone="info"
        title="An order reached its price"
        live
        actions={
          <>
            <Button size="sm" variant="primary" onClick={() => {
              store.set({ readyOrder: { id: ready.id, review: true } });
              navigate({ view: "overview", tab: "trading" });
            }}>
              Review fill
            </Button>
            <Button size="sm" onClick={() => store.set({ readyOrder: null })}>
              Later
            </Button>
          </>
        }
      >
        Review the simulated fill, then approve it in your wallet.
      </Banner>
    </div>
  );
}

function KeychainStrip() {
  const status = useStore(store, (s) => s.settings?.keychainStatus ?? "ok");
  const route = useStore(store, (s) => s.route.view);
  if (status === "ok" || route === "settings") {
    return null;
  }
  const title =
    status === "locked"
      ? "The system keyring is locked"
      : status === "denied"
        ? "System keyring access was declined"
        : "The system keyring is unavailable";
  return (
    <div class="strip">
      <Banner
        tone="warning"
        icon={<IconLock />}
        title={title}
        actions={
          <Button size="sm" onClick={() => openSettings("security")}>
            Review
          </Button>
        }
      >
        Hosted models and saved RPC URLs are paused. Local models without keys keep working.
      </Banner>
    </div>
  );
}
