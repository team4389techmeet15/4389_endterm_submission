import type { ComponentChildren } from "preact";
import { useEffect, useRef } from "preact/hooks";
import { ANVIL, chainName, shortAddress } from "../lib/format";
import { useStore } from "../lib/store";
import { navigate, newConversation, openSettings, store, type Route } from "../state/app";
import { ChatList } from "../views/Sidebar";
import { IHome, IOverview, IPlus, ISettingsCog, IShield, IUsers, Logo } from "./icons";
import { ThemeButton } from "./TopBar";
import { openPalette } from "./CommandPalette";
import { useMobileLayout } from "./useMobileLayout";

// The reference shows the indicator 30 ms after the app appears (showApp).
const FIRST_PLACE_MS = 30;

// Moves #nind to the selected row, as the reference's moveInd does; rows outside #snav hide it.
function moveIndicator(nav: HTMLElement, route: Route, instant: boolean): void {
  // The fixed top part has its own indicator; the one in the scrolling part marks a chat.
  const chatInd = nav.querySelector<HTMLElement>("#nind");
  const topInd = nav.querySelector<HTMLElement>("#nind-top");
  if (!chatInd || !topInd) return;
  const chat = route.view === "agent" ? route.conversationId : null;
  const t = chat
    ? nav.querySelector<HTMLElement>(`.chat-i[data-chat="${chat}"]`)
    : nav.querySelector<HTMLElement>(`.ni[data-view="${route.view}"]`);
  const ind = t?.closest(".snav-top") ? topInd : chatInd;
  (ind === topInd ? chatInd : topInd).classList.remove("on");
  if (!t) {
    ind.classList.remove("on");
    return;
  }
  if (instant || !ind.classList.contains("on")) ind.classList.add("instant");
  ind.style.transform = `translateY(${t.offsetTop}px)`;
  ind.style.height = `${t.offsetHeight}px`;
  void ind.offsetWidth;
  ind.classList.remove("instant");
  ind.classList.add("on");
}

// One section row: on when its view is open, except the Agent row while a chat is open.
function NavItem({ view, route, icon, label, count }: { view: Route["view"]; route: Route; icon: ComponentChildren; label: string; count?: string }) {
  const on = route.view === view && !(route.view === "agent" && route.conversationId);
  const go = () => navigate(view === "agent" ? { view: "agent", conversationId: null } : ({ view } as Route));
  return (
    <button type="button" class={`ni${on ? " on" : ""}`} data-view={view} aria-current={on ? "page" : undefined} onClick={go}>
      {icon}
      {label}
      {count !== undefined && <span class="ct" id={count} />}
    </button>
  );
}

// The account row at the foot of the sidebar: whether a wallet is connected, its shortened address and the
// active network. The address opens the Wallet page and the gear opens Settings.
function Account({ route }: { route: Route }) {
  const address = useStore(store, (s) => (s.wallet?.connected ? s.wallet.address : undefined));
  const chainId = useStore(store, (s) => s.settings?.rpcs.find((r) => r.isActive)?.chainId);
  const network = chainId === undefined ? "No network" : chainId === ANVIL ? "Local test network" : chainName(chainId);
  const shown = address ? shortAddress(address) : "No wallet connected";
  return (
    <div class="sacct">
      <button
        type="button"
        class={`sacct-main${route.view === "wallet" ? " on" : ""}`}
        id="ava"
        aria-label={`Wallet: ${shown}, ${network}`}
        aria-current={route.view === "wallet" ? "page" : undefined}
        title={address}
        onClick={() => navigate({ view: "wallet" })}
      >
        <span class={`sacct-dot${address ? " on" : ""}`} aria-hidden="true" />
        <span class="sacct-text">
          <span class="sacct-addr">{shown}</span>
          <span class="sacct-net">{network}</span>
        </span>
      </button>
      <button
        type="button"
        class={`sacct-gear${route.view === "settings" ? " on" : ""}`}
        title="Settings"
        aria-label="Settings"
        aria-current={route.view === "settings" ? "page" : undefined}
        onClick={() => navigate({ view: "settings" })}
      >
        <ISettingsCog />
      </button>
    </div>
  );
}

// The reference's sidebar: brand, sections with the sliding indicator, the Chats list, then the account row.
export function SideNav({ open, onClose }: { open: boolean; onClose: () => void }) {
  const mobile = useMobileLayout();
  const rpc = useStore(store, (s) => s.settings?.rpcs.find((r) => r.id === s.settings?.activeRpcId));
  const route = useStore(store, (s) => s.route);
  const conversations = useStore(store, (s) => s.conversations);
  const nav = useRef<HTMLElement>(null);
  const placed = useRef(false);

  useEffect(() => {
    const el = nav.current;
    if (!el) return;
    if (!placed.current) {
      placed.current = true;
      const t = window.setTimeout(() => moveIndicator(el, store.get().route, true), FIRST_PLACE_MS);
      return () => window.clearTimeout(t);
    }
    const f = window.requestAnimationFrame(() => moveIndicator(el, store.get().route, false));
    return () => window.cancelAnimationFrame(f);
  }, [route, conversations]);

  return (
    <aside class="side" id="side" inert={mobile && !open} onKeyDown={(e) => {
      if (e.key === "Escape" && open) { e.preventDefault(); onClose(); document.getElementById("hamb")?.focus(); }
    }}>
      <div class="brand"><Logo />Verity{mobile && <button type="button" class="mobile-network" onClick={() => openSettings("network")}><i />{rpc ? chainName(rpc.chainId) : "Network"}</button>}</div>
      <button type="button" class="mobile-new-chat" onClick={() => { onClose(); void newConversation(); }}><IPlus />New chat</button>
      <button type="button" class="mobile-search" onClick={() => { onClose(); openPalette(); }}><IChatSearch />Search chats and actions</button>
      <div class="sep" />
      <nav class="snav" id="snav" ref={nav} aria-label="Sections">
        <span class="nind" id="nind" />
        {/* The sections and the Chats header stay at the top while the chats scroll under them. */}
        <div class="snav-top">
          <span class="nind" id="nind-top" />
          <NavItem view="agent" route={route} icon={<IHome />} label="Chat" count="ctAgent" />
          <div class="sep" style={{ margin: "20px 0" }} />
          <div class="slab">Payments</div>
          <NavItem view="overview" route={route} icon={<IOverview />} label="Overview" />
          <NavItem view="approvals" route={route} icon={<IShield />} label="Grants" count="ctProp" />
          <NavItem view="contacts" route={route} icon={<IUsers />} label="Contacts" />
          <div class="sep" style={{ margin: "20px 0" }} />
          <div class="slab">
            Chats
            <button type="button" id="newChat" title="New chat" aria-label="New chat" onClick={() => void newConversation()}>
              <IPlus size={14} />
            </button>
          </div>
        </div>
        <ChatList />
      </nav>
      <nav class="sfoot" aria-label="App">
        <div class="sep" />
        <Account route={route} />
      </nav>
      {mobile && <div class="mobile-side-footer"><ThemeButton /></div>}
    </aside>
  );
}

// Search stays available in the phone drawer.
function IChatSearch() {
  return <svg class="i" viewBox="0 0 16 16" aria-hidden="true"><circle cx="7" cy="7" r="4.5" /><path d="m10.5 10.5 3 3" /></svg>;
}
