import type { ComponentChildren } from "preact";
import { useContext } from "preact/hooks";
import type { WalletStateView } from "../bridge/api";
import { chainName } from "../lib/format";
import { useStore } from "../lib/store";
import { draftInNewChat, store } from "../state/app";
import { copyText } from "./copy";
import { Button } from "./Button";
import { ICopy } from "./icons";
import { WalletCard } from "./WalletCard";
import { ChainHeadContext } from "./chainHead";

// Shows the reference's metal fallback card and actions using the connected account.
export function WalletBanner({ wallet, revealed, onReveal, children }: {
  wallet: WalletStateView;
  revealed: boolean;
  onReveal: () => void;
  children: ComponentChildren;
}) {
  const profile = useStore(store, (s) => s.settings?.rpcs.find((r) => r.id === s.settings?.activeRpcId));
  const model = useStore(store, (s) => s.settings?.models.find((m) => m.id === s.settings?.defaultModelId));
  const { blockNumber } = useContext(ChainHeadContext);
  return (
    <section class="wl-banner" aria-label="Wallet balance">
      <div class="wl-bcard">
        <div class="wl-slot" id="wlCardSlot">
          <WalletCard revealed={revealed} onReveal={onReveal} details={{
            blkNet: chainName(profile?.chainId ?? wallet.reportedChainId),
            blkV: blockNumber === null ? "—" : `#${blockNumber.toLocaleString("en-US")}`,
            model: model?.label ?? "No model selected",
          }} />
        </div>
        <p class="wl-cardhint">Hover the card to turn it over</p>
      </div>
      <div class="wl-bmain">
        <div class="wl-btop"><span class="wl-eyebrow"><i class="live-dot" />Verity wallet · {profile?.chainName ?? "No active network"}</span></div>
        <small class="wl-blab">Available balance</small>
        {children}
        <div class="wl-bacts">
          <Button variant="pri" disabled={!wallet.connected || wallet.source !== "bridge"} onClick={() => void draftInNewChat("Send 0.01 ETH to ")}>Send</Button>
          <Button disabled={!wallet.address} onClick={() => wallet.address && void copyText(wallet.address, "Receiving address copied") }><ICopy />Receive</Button>
        </div>
        <p class="field-help">Receive copies your address. Send opens a new chat to prepare a payment.</p>
      </div>
    </section>
  );
}
