import type { Route } from "../state/app";
import { AgentView } from "./agent/AgentView";
import { ContactsView } from "./ContactsView";
import { GrantsPage } from "./GrantsView";
import { HelpView } from "./HelpView";
import { OverviewView } from "./overview/OverviewView";
import { SettingsView } from "./SettingsView";
import { WalletView } from "../views/WalletView";

// The content of each shell view slot. Later tasks replace each existing view with its Verity screen.
export function ViewSlot({ route }: { route: Route }) {
  switch (route.view) {
    case "agent":
      return <AgentView conversationId={route.conversationId} />;
    case "overview":
      return <OverviewView tab={route.tab ?? "portfolio"} />;
    case "approvals":
      return <GrantsPage />;
    case "contacts":
      return <ContactsView />;
    case "wallet":
      return <WalletView />;
    case "help":
      return <HelpView />;
    case "settings":
      return <SettingsView />;
    default:
      return null;
  }
}
