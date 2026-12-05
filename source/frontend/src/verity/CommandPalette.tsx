import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { createStore, useStore } from "../lib/store";
import { draftInNewChat, navigate, newConversation, setPickerOpen, setTheme, store } from "../state/app";
import { IChat, IClock, IDownload, IGas, IGear, IHelp, IHome, IMoon, IOverview, IPlus, ISend, IShield, IUsers, IWallet, Svg } from "./icons";
import { viewTransition } from "./motion";
import { openTray } from "./Tray";

const palette = createStore({ open: false });

export function openPalette(): void {
  palette.set({ open: true });
}

export function togglePalette(): void {
  palette.set((p) => ({ open: !p.open }));
}

function closePalette(): void {
  palette.set({ open: false });
}

interface Item {
  label: string;
  icon: ComponentChildren;
  run: () => void;
}

// The reference's ckBuild lists: pages, actions and chats. The statement download is inert (spec 5.4.1).
function buildGroups(): [string, Item[]][] {
  const s = store.get();
  const next = s.ui.theme === "dark" ? "light" : "dark";
  const pages: Item[] = [
    { label: "Chat", icon: <IHome size={16} />, run: () => navigate({ view: "agent", conversationId: null }) },
    { label: "Overview", icon: <IOverview size={16} />, run: () => navigate({ view: "overview" }) },
    { label: "Grants", icon: <IShield size={16} />, run: () => navigate({ view: "approvals" }) },
    { label: "Contacts", icon: <IUsers size={16} />, run: () => navigate({ view: "contacts" }) },
    { label: "Wallet", icon: <IWallet size={16} />, run: () => navigate({ view: "wallet" }) },
    { label: "Settings", icon: <IGear size={16} />, run: () => navigate({ view: "settings" }) },
    { label: "Help", icon: <IHelp size={16} />, run: () => navigate({ view: "help" }) },
  ];
  const actions: Item[] = [
    { label: "New chat", icon: <IPlus size={16} />, run: () => void newConversation() },
    { label: "Send ETH…", icon: <ISend />, run: () => void draftInNewChat("Send 0.01 ETH to ") },
    { label: "Check gas", icon: <IGas />, run: () => void draftInNewChat("Is gas cheap right now?") },
    { label: "Download statement (PDF)", icon: <IDownload />, run: () => undefined },
    { label: `Switch to ${next} theme`, icon: <IMoon />, run: () => viewTransition(() => setTheme(next), {}) },
    { label: "Notifications", icon: <IClock />, run: openTray },
    { label: "Choose model", icon: <IGear size={16} />, run: () => { if (store.get().route.view !== "agent") navigate({ view: "agent", conversationId: null }); setPickerOpen(true); } },
  ];
  const chats: Item[] = s.conversations.map((c) => ({
    label: c.name,
    icon: <IChat />,
    run: () => navigate({ view: "agent", conversationId: c.id }),
  }));
  return [["Pages", pages], ["Actions", actions], ["Chats", chats]];
}

// Keeps the items whose label contains the query.
function filterGroups(groups: [string, Item[]][], q: string): [string, Item[]][] {
  const needle = q.toLowerCase();
  return groups
    .map(([name, items]) => [name, items.filter((x) => !q || x.label.toLowerCase().includes(needle))] as [string, Item[]])
    .filter(([, items]) => items.length > 0);
}

// The reference's #cmdk palette: a search field over pages, actions and chats, driven by arrows and Enter.
export function CommandPalette() {
  const open = useStore(palette, (p) => p.open);
  const [q, setQ] = useState("");
  const [idx, setIdx] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const groups = open ? filterGroups(buildGroups(), q.trim()) : [];
  const items = groups.flatMap(([, g]) => g);
  const on = Math.min(idx, Math.max(0, items.length - 1));

  useEffect(() => {
    if (!open) return;
    setQ("");
    setIdx(0);
    const t = window.setTimeout(() => input.current?.focus(), 30);
    return () => window.clearTimeout(t);
  }, [open]);

  useEffect(() => {
    list.current?.querySelector(".ck-i.on")?.scrollIntoView({ block: "nearest" });
  }, [on, q]);

  function run(i: number): void {
    const item = items[i];
    if (!item) return;
    closePalette();
    item.run();
  }

  function onKey(e: KeyboardEvent): void {
    if ((e.key === "ArrowDown" || e.key === "ArrowUp") && items.length) {
      e.preventDefault();
      setIdx((on + (e.key === "ArrowDown" ? 1 : -1) + items.length) % items.length);
    } else if (e.key === "Enter") {
      e.preventDefault();
      run(on);
    } else if (e.key === "Escape") {
      e.preventDefault();
      closePalette();
    }
  }

  let k = 0;
  return (
    <div class={`cmdk${open ? " open" : ""}`} id="cmdk" onClick={(e) => e.target === e.currentTarget && closePalette()}>
      <div class="ck-in">
        <div class="ck-s">
          <Svg><circle cx="7" cy="7" r="4.5" /><path d="m10.5 10.5 3 3" /></Svg>
          <input
            id="ckIn"
            ref={input}
            placeholder="Search pages, actions and transactions…"
            spellcheck={false}
            value={q}
            onInput={(e) => { setQ((e.currentTarget as HTMLInputElement).value); setIdx(0); }}
            onKeyDown={onKey}
          />
        </div>
        <div class="ck-l" id="ckL" ref={list}>
          {open && groups.length === 0 && <div class="ck-e">Nothing matches “{q.trim()}”</div>}
          {groups.map(([name, g]) => [
            <div class="ck-g" key={`g-${name}`}>{name}</div>,
            ...g.map((x) => {
              const i = k++;
              return (
                <button type="button" key={`${name}-${i}`} class={`ck-i${i === on ? " on" : ""}`} data-ck={i} onClick={() => run(i)} onMouseMove={() => i !== on && setIdx(i)}>
                  {x.icon}
                  <span>{x.label}</span>
                </button>
              );
            }),
          ])}
        </div>
      </div>
    </div>
  );
}
