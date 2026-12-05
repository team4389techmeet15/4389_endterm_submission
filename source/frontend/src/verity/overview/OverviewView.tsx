import type { OverviewTab } from "../../state/app";
import { ProtocolScreen, TabBar } from "./ProtocolTabs";
import { Transactions } from "./Transactions";

// The Overview screen: a tab bar over the transactions and the protocol screens.
export function OverviewView({ tab }: { tab: OverviewTab }) {
  return (
    <div class="scroller" id="ovScroll">
      <div class="page" id="ovPage">
        <TabBar tab={tab} />
        {tab === "portfolio" ? <Transactions /> : <div class="proto"><ProtocolScreen tab={tab} /></div>}
      </div>
    </div>
  );
}
