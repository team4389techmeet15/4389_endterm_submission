import type { VNode } from "preact";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type ContactView } from "../../bridge/api";
import { short } from "../../lib/format";
import { ContactAvatar } from "../ContactAvatar";
import { Popover } from "../Popover";
import { walletCommandMenus } from "./prompts";

export interface SlashActions {
  setText: (text: string, caret?: number) => void;
  prefill: (text: string) => void;
  submit: (text: string) => void;
  attach: () => void;
  newChat: () => void;
  toggleTheme: () => void;
}

interface SlashItem {
  grp: string;
  key: string;
  command?: string;
  hint?: string;
  contact?: ContactView;
  run: () => void;
}

interface Command {
  name: string;
  hint: string;
  run: (a: SlashActions) => void;
}

// The reference's CMDS, with the ones the app can really do; attach is the way to add a PDF or photo.
const COMMANDS: Command[] = [
  { name: "send", hint: "Draft an ETH transfer", run: (a) => a.prefill("Send 0.01 ETH to ") },
  { name: "portfolio", hint: "What my wallet is worth", run: (a) => a.submit("What's my portfolio worth?") },
  { name: "history", hint: "Recent transactions and a statement", run: (a) => a.submit("Show my transaction history") },
  { name: "gas", hint: "Current gas prices", run: (a) => a.submit("Is gas cheap right now?") },
  { name: "attach", hint: "Add a PDF or photo", run: (a) => a.attach() },
  { name: "new", hint: "Start a new chat", run: (a) => a.newChat() },
  { name: "theme", hint: "Switch light and dark", run: (a) => a.toggleTheme() },
];

// Contacts are read again when the menu needs them and the last read is older than this.
const CONTACTS_FRESH_MS = 5000;

const slug = (label: string) => label.toLowerCase().replace(/\s+/g, "-");
const firstName = (c: ContactView) => c.label.split(" ")[0] ?? c.label;

// The reference's matchContacts: contacts whose name or address contains q, by name.
function matchContacts(contacts: ContactView[], q: string, n: number): ContactView[] {
  const s = q.toLowerCase();
  return contacts
    .filter((c) => !s || c.label.toLowerCase().includes(s) || c.address.toLowerCase().includes(s))
    .sort((a, b) => a.label.localeCompare(b.label))
    .slice(0, n);
}

// The wallet command examples that the "/" menu offers: a group by its name, or any example whose label contains q.
function exampleItems(q: string, a: SlashActions): SlashItem[] {
  const out: SlashItem[] = [];
  for (const menu of walletCommandMenus) {
    const group = slug(menu.label);
    const whole = group === q;
    for (const p of menu.prompts) {
      if (whole || (q.length > 1 && p.label.toLowerCase().includes(q))) {
        out.push({ grp: menu.label, key: `${group}:${p.label}`, command: group, hint: p.label, run: () => a.prefill(p.text) });
      }
    }
  }
  return out.slice(0, 16);
}

function groupRows(q: string, a: SlashActions): SlashItem[] {
  return walletCommandMenus.filter((m) => slug(m.label).startsWith(q) && slug(m.label) !== q).map((m) => ({
    grp: "Examples",
    key: `group:${m.label}`,
    command: slug(m.label),
    hint: `${m.prompts.length} examples`,
    run: () => a.setText(`/${slug(m.label)}`),
  }));
}

// The reference's slashSync list: "/" commands, or contacts after "send ... to".
function buildItems(text: string, caret: number, contacts: ContactView[], a: SlashActions): SlashItem[] {
  if (/^\/\S*$/.test(text)) {
    const q = text.slice(1).toLowerCase();
    const cmds = COMMANDS.filter((c) => c.name.startsWith(q)).map<SlashItem>((c) => ({ grp: "Commands", key: `cmd:${c.name}`, command: c.name, hint: c.hint, run: () => c.run(a) }));
    return q === "" ? cmds : [...cmds, ...groupRows(q, a), ...exampleItems(q, a)];
  }
  const before = text.slice(0, caret);
  const m = before.match(/\b(?:send|pay|transfer)\b[^\n/]*?\bto(\s+(\S*))?$/i);
  const part = m ? (m[2] ?? "") : "";
  if (!m || /^0x[0-9a-f]{6,}/i.test(part) || /\.eth$/i.test(part)) return [];
  const start = caret - part.length;
  const pre = m[1] ? "" : " ";
  return matchContacts(contacts, part, 6)
    .filter((c) => firstName(c).toLowerCase() !== part.toLowerCase())
    .map<SlashItem>((c) => ({
      grp: "Contacts",
      key: `contact:${c.id}`,
      contact: c,
      run: () => {
        const next = text.slice(0, start) + pre + firstName(c) + " " + text.slice(caret).replace(/^\S*/, "").trimStart();
        a.setText(next, start + pre.length + firstName(c).length + 1);
      },
    }));
}

// The reference's menuHTML: groups of rows, a command row or a contact row each.
function MenuRows({ items, index, width, onPick }: { items: SlashItem[]; index: number; width: number; onPick: (i: number) => void }) {
  const rows: VNode[] = [];
  let lastGrp = "";
  items.forEach((it, i) => {
    if (it.grp !== lastGrp) {
      rows.push(<div key={`g${it.grp}`} class="ph">{it.grp}</div>);
      lastGrp = it.grp;
    }
    const on = i === index ? "on2" : "";
    rows.push(
      <button key={it.key} type="button" class={`pi ${on}`} data-sl={i} onMouseDown={(e) => { e.preventDefault(); onPick(i); }}>
        {it.contact ? (
          <>
            <ContactAvatar name={it.contact.label} cls="sm" />
            <span>{it.contact.label}<small>{/^0x/i.test(it.contact.address) ? short(it.contact.address) : it.contact.address}</small></span>
          </>
        ) : (
          <>
            <b>/{it.command}</b>
            <span style={{ color: "var(--muted)" }}>{it.hint}</span>
          </>
        )}
      </button>,
    );
  });
  return <div class="smenu" style={{ width: `${Math.min(320, width)}px` }}>{rows}</div>;
}

// Saved contacts, read once the menu first needs them.
function useContacts(needed: boolean, text: string): ContactView[] {
  const [contacts, setContacts] = useState<ContactView[]>([]);
  const readAt = useRef(0);
  useEffect(() => {
    if (!needed || Date.now() - readAt.current < CONTACTS_FRESH_MS) return;
    readAt.current = Date.now();
    let alive = true;
    desktopAPI.listContacts().then((r) => alive && setContacts(r.contacts), () => undefined);
    return () => {
      alive = false;
    };
  }, [needed, needed ? text : ""]);
  return contacts;
}

export interface Slash {
  menu: VNode;
  open: boolean;
  onKey: (e: KeyboardEvent) => boolean;
  reopen: () => void;
}

// The reference's slashSync, runSlash and slashKey: one small menu above the message box.
export function useSlash(opts: { text: string; caret: number; anchor: HTMLElement | null; actions: SlashActions }): Slash {
  const { text, caret, anchor, actions } = opts;
  const [index, setIndex] = useState(0);
  const [closedFor, setClosedFor] = useState<string | null>(null);
  const contacts = useContacts(/\b(?:send|pay|transfer)\b/i.test(text), text);
  // A text set by a menu choice keeps the menu closed until the next edit, as the reference does; "/" text keeps it open.
  const guarded: SlashActions = {
    ...actions,
    setText: (t, c) => {
      if (!t.startsWith("/")) setClosedFor(t);
      actions.setText(t, c);
    },
    prefill: (t) => {
      setClosedFor(t);
      actions.prefill(t);
    },
  };
  const items = buildItems(text, caret, contacts, guarded);
  const open = items.length > 0 && closedFor !== text;
  const at = Math.min(index, Math.max(0, items.length - 1));

  // The reference's slashPlace: the menu keeps its bottom edge above the box as its height changes.
  useLayoutEffect(() => {
    const pop = document.getElementById("pop");
    if (!open || !pop || !anchor) return;
    pop.style.top = `${Math.max(8, anchor.getBoundingClientRect().top - pop.offsetHeight - 8)}px`;
  }, [open, items.length, at]);

  function run(i: number): void {
    const it = items[i];
    if (!it) return;
    if (!it.contact) actions.setText("");
    it.run();
    setIndex(0);
  }

  function onKey(e: KeyboardEvent): boolean {
    if (!open) return false;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      setIndex((at + (e.key === "ArrowDown" ? 1 : -1) + items.length) % items.length);
      e.preventDefault();
      return true;
    }
    if (e.key === "Enter" || e.key === "Tab") {
      e.preventDefault();
      run(at);
      return true;
    }
    if (e.key === "Escape") {
      e.preventDefault();
      setClosedFor(text);
      return true;
    }
    return false;
  }

  return {
    open,
    onKey,
    reopen: () => {
      setIndex(0);
      setClosedFor(null);
    },
    menu: (
      <Popover anchor={anchor} open={open} onClose={() => setClosedFor(text)} place="above">
        <MenuRows items={items} index={at} width={anchor?.offsetWidth ?? 320} onPick={run} />
      </Popover>
    ),
  };
}
