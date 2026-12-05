import type { FunctionComponent } from "preact";
import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type RailgunWalletView } from "../bridge/api";
import { useStore } from "../lib/store";
import { navigate, setTheme, store, type Route } from "../state/app";
import { openPalette } from "./CommandPalette";
import { IGear, IHelp, IHome, IOverview, IShield, IUsers, IWallet, Svg } from "./icons";
import { viewTransition } from "./motion";
import { Bell } from "./Tray";
import { ModelButton } from "./agent/ModelPopover";
import { syncState } from "./agent/RailgunSyncCard";
import { useMobileLayout } from "./useMobileLayout";

// The reference's TITLES: the name and icon of each view in the top bar.
const TITLES: Record<string, [string, FunctionComponent<{ size?: number }>]> = {
  agent: ["Chat", IHome],
  overview: ["Overview", IOverview],
  approvals: ["Grants", IShield],
  contacts: ["Contacts", IUsers],
  wallet: ["Wallet", IWallet],
  settings: ["Settings", IGear],
  help: ["Help", IHelp],
};

// The top bar title, with the chat name as a crumb while a chat is open (the reference's setTitle).
function Title({ route }: { route: Route }) {
  const chatName = useStore(store, (s) =>
    route.view === "agent" && route.conversationId ? s.conversations.find((c) => c.id === route.conversationId)?.name : undefined,
  );
  const [name, Icon] = TITLES[route.view] ?? ["", null];
  return (
    <div class="ttl" id="ttl">
      {Icon && <Icon size={16} />}
      {chatName !== undefined ? (
        <>
          <span class="crumb">{name}</span>
          <span class="crumb">/</span>
          <span role="heading" aria-level={1}>{chatName}</span>
        </>
      ) : (
        <span>{name}</span>
      )}
    </div>
  );
}

// The theme switch names the theme it switches to, as the reference's syncThemeBtn does.
export function ThemeButton() {
  const theme = useStore(store, (s) => s.ui.theme);
  const label = theme === "dark" ? "Switch to light theme" : "Switch to dark theme";
  return (
    <button
      type="button"
      class="chipbtn icon"
      id="themeBtn"
      title={label}
      aria-label={label}
      onClick={(e) => viewTransition(() => setTheme(theme === "dark" ? "light" : "dark"), e)}
    >
      <svg class="i th-moon" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true">
        <path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8Z" />
      </svg>
      <svg class="i th-sun" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true">
        <circle cx="8" cy="8" r="2.9" />
        <path d="M8 1.6v1.6M8 12.8v1.6M1.6 8h1.6M12.8 8h1.6M3.5 3.5l1.1 1.1M11.4 11.4l1.1 1.1M3.5 12.5l1.1-1.1M11.4 4.6l1.1-1.1" />
      </svg>
    </button>
  );
}

// The private wallet's sync, visible from every page: progress while a sync runs, "Synced" after.
function PrivateSyncChip() {
  const [view, setView] = useState<RailgunWalletView | null>(null);
  useEffect(() => {
    const read = () => desktopAPI.getRailgunWallet().then(setView, () => setView(null));
    void read();
    const id = window.setInterval(() => void read(), 5000);
    return () => window.clearInterval(id);
  }, []);
  const sync = view ? syncState(view, false) : null;
  if (!sync) return null;
  const label = sync.tone === "ok" ? "Synced" : sync.tone === "paused" ? "Sync paused" : "Syncing";
  const tip = `${sync.title}. ${sync.detail}`;
  return (
    <button type="button" class="chipbtn" id="privateSyncBtn" title={tip} aria-label={tip} onClick={() => navigate({ view: "settings" })}>
      <IShield size={14} />
      <span class="hide-s">{label}</span>
      {sync.tone !== "ok" && sync.percent !== null && <b>{sync.percent}%</b>}
    </button>
  );
}

// The reference's header.top: menu button for narrow windows, title, notifications, theme and search.
export function TopBar({ route, onMenu, menuOpen }: { route: Route; onMenu: () => void; menuOpen: boolean }) {
  const mobile = useMobileLayout();
  const conv = useStore(store, (s) => route.view === "agent" ? s.conversations.find((c) => c.id === route.conversationId) : undefined);
  const page = mobile && route.view !== "agent";
  return (
    <header class="top">
      {page && <button type="button" class="xbtn mobile-back" aria-label="Back to chat" onClick={() => navigate({ view: "agent", conversationId: null })}><Svg><path d="m10 3-5 5 5 5" /></Svg></button>}
      <button type="button" class={`xbtn hamb${page ? " page-menu" : ""}`} id="hamb" aria-label="Open menu" aria-expanded={menuOpen} aria-controls="side" onClick={onMenu}>
        <Svg><path d="M2.5 5h11M2.5 11h7" /></Svg>
      </button>
      {mobile && !page ? <ModelButton conv={conv} header /> : <Title route={route} />}
      <span class="sp" />
      <button
        type="button"
        class={`chipbtn icon${route.view === "help" ? " on" : ""}`}
        id="helpBtn"
        title="Help"
        aria-label="Help"
        aria-current={route.view === "help" ? "page" : undefined}
        onClick={() => navigate({ view: "help" })}
      >
        <IHelp size={15} />
      </button>
      <PrivateSyncChip />
      <Bell />
      {!mobile && <ThemeButton />}
      {!mobile && <button type="button" class="chipbtn" id="cmdBtn" onClick={openPalette}>
        <svg class="i" viewBox="0 0 16 16" style={{ width: "14px", height: "14px" }} aria-hidden="true">
          <circle cx="7" cy="7" r="4.5" />
          <path d="m10.5 10.5 3 3" />
        </svg>
        <span class="hide-s">Search</span>
      </button>}
    </header>
  );
}
