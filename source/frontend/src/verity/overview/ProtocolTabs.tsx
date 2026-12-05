import { useStore } from "../../lib/store";
import { navigate, store, type OverviewTab } from "../../state/app";
import { BridgeView } from "../../views/BridgeView";
import { FlashView } from "../../views/FlashView";
import { GMXView } from "../../views/GMXView";
import { LendingView } from "../../views/LendingView";
import { LPView } from "../../views/LPPanel";
import { MorphoView } from "../../views/MorphoView";
import { StakingView } from "../../views/StakingView";
import { TradingView } from "../../views/TradingView";
import { Segmented } from "../Segmented";

export const TAB_ITEMS: { id: OverviewTab; label: string }[] = [
  { id: "portfolio", label: "Transactions" },
  { id: "trading", label: "Trading" },
  { id: "gmx", label: "GMX" },
  { id: "lending", label: "Lending" },
  { id: "morpho", label: "Morpho" },
  { id: "staking", label: "Staking" },
  { id: "flash", label: "Flash" },
  { id: "lp", label: "LP" },
  { id: "bridge", label: "Bridge" },
];

// The tab bar over the overview: Transactions first, then one tab per protocol screen.
export function TabBar({ tab }: { tab: OverviewTab }) {
  return (
    <div class="protocol-tabs" style={{ marginBottom: "18px" }}>
      <Segmented items={TAB_ITEMS} value={tab} onChange={(id) => navigate({ view: "overview", tab: id as OverviewTab })} />
    </div>
  );
}

// The protocol screen of a tab; each keeps its own reads and safety notes.
export function ProtocolScreen({ tab }: { tab: Exclude<OverviewTab, "portfolio"> }) {
  const wallet = useStore(store, (s) => s.wallet);
  const rpc = useStore(store, (s) => s.settings?.activeRpcId);
  switch (tab) {
    case "trading":
      return <TradingView />;
    case "gmx":
      return <GMXView />;
    case "lending":
      return <LendingView key={`${wallet?.address}|${rpc}`} />;
    case "morpho":
      return <MorphoView />;
    case "staking":
      return <StakingView />;
    case "flash":
      return <FlashView />;
    case "lp":
      return <LPView />;
    case "bridge":
      return <BridgeView />;
  }
}
