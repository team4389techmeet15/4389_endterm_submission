import { useRef, useState } from "preact/hooks";
import { createStore, useStore } from "../lib/store";
import { Popover } from "./Popover";

const tray = createStore({ open: false });

// Opens the notifications tray from elsewhere, such as the command palette.
export function openTray(): void {
  tray.set({ open: true });
}

type Tab = "all" | "pay" | "in";
const TABS: { id: Tab; label: string }[] = [
  { id: "all", label: "All" },
  { id: "pay", label: "Payments" },
  { id: "in", label: "Incoming" },
];
// The reference's empty-state text for each tab.
const EMPTY: Record<Tab, string> = { all: "You're all caught up", pay: "No payments yet", in: "No incoming transfers yet" };

// The reference's notifications popover (openNotifs, paintNf). It is inert (spec 5.4.1): there are no notifications yet,
// tabs switch locally, and "Mark all read" and "Clear" change nothing and send nothing.
function TrayBody() {
  const [tab, setTab] = useState<Tab>("all");
  return (
    <>
      <div class="nf-h">
        <b>Notifications</b>
        <button type="button" data-nfa="read">Mark all read</button>
        <button type="button" data-nfa="clear" style={{ marginLeft: "10px" }}>Clear</button>
      </div>
      <div class="nf-tabs">
        {TABS.map((t) => (
          <button type="button" key={t.id} data-nft={t.id} class={tab === t.id ? "on" : ""} onClick={() => setTab(t.id)}>{t.label}</button>
        ))}
      </div>
      <div class="nf-l"><div class="nf-e">{EMPTY[tab]}</div></div>
    </>
  );
}

// #bellBtn and its tray. The unread dot stays off while the tray is inert.
export function Bell() {
  const open = useStore(tray, (t) => t.open);
  const setOpen = (v: boolean) => tray.set({ open: v });
  const btn = useRef<HTMLButtonElement>(null);
  return (
    <>
      <button type="button" class="chipbtn icon" id="bellBtn" ref={btn} title="Notifications" aria-label="Notifications" aria-expanded={open} onClick={() => setOpen(!open)}>
        <svg class="i" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true">
          <path d="M4 6.5a4 4 0 0 1 8 0c0 3 1.3 4.3 1.5 4.5h-11C2.7 10.8 4 9.5 4 6.5Z" />
          <path d="M6.6 13.2a1.5 1.5 0 0 0 2.8 0" />
        </svg>
        <span class="bdot" id="bellDot" />
      </button>
      <Popover anchor={btn.current} open={open} onClose={() => setOpen(false)} align="right" cls="nf-pop">
        <TrayBody />
      </Popover>
    </>
  );
}
