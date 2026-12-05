import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type ConversationView, type ModelConnectionView, type ReasoningEffort as Effort } from "../../bridge/api";
import { describeThrown } from "../../lib/errors";
import { chainName, describeConnection } from "../../lib/format";
import { useStore } from "../../lib/store";
import { openSettings, refreshConversations, refreshSettings, setExplainOnly, setPickerOpen, store, toast } from "../../state/app";
import { setEffort, useEffort } from "../../state/effort";
import { IOk, LogoMark } from "../icons";
import { Popover } from "../Popover";

const EFFORT_NAMES: Record<Effort, string> = { fast: "Fast", balanced: "Balanced", thorough: "Thorough" };
const EFFORT_DESC: Record<Effort, string> = {
  fast: "Lower reasoning depth and tighter tool-call budget. Security and simulation checks always run.",
  balanced: "Balanced reasoning depth and tool-call budget. Security and simulation checks always run.",
  thorough: "Deeper reasoning and a larger tool-call budget. Security and simulation checks always run.",
};
const EFFORT_KEYS: Effort[] = ["fast", "balanced", "thorough"];

// Drag, click a label, or use the arrow keys to pick Fast, Balanced, or Thorough.
export function EffortSlider() {
  const effort = useEffort();
  const root = useRef<HTMLDivElement>(null);
  const [dragAt, setDragAt] = useState<number | null>(null);
  const i = EFFORT_KEYS.indexOf(effort);
  const p = dragAt ?? i * 50;

  const set = (k: Effort) => setEffort(k);

  function onTrackDown(e: PointerEvent): void {
    const track = e.currentTarget as HTMLElement;
    e.preventDefault();
    root.current?.focus();
    const pos = (x: number) => {
      const r = track.getBoundingClientRect();
      return Math.max(0, Math.min(1, (x - r.left) / r.width));
    };
    const move = (ev: PointerEvent) => setDragAt(pos(ev.clientX) * 100);
    const up = (ev: PointerEvent) => {
      setDragAt(null);
      document.removeEventListener("pointermove", move);
      document.removeEventListener("pointerup", up);
      set(EFFORT_KEYS[Math.round(pos(ev.clientX) * 2)] ?? "balanced");
    };
    move(e);
    document.addEventListener("pointermove", move);
    document.addEventListener("pointerup", up);
  }

  function onKeyDown(e: KeyboardEvent): void {
    if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      set(EFFORT_KEYS[Math.min(2, i + 1)] ?? effort);
      e.preventDefault();
    }
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      set(EFFORT_KEYS[Math.max(0, i - 1)] ?? effort);
      e.preventDefault();
    }
  }

  return (
    <div
      class={`effsl${dragAt !== null ? " drag" : ""}`}
      id="effSl"
      ref={root}
      role="slider"
      tabIndex={0}
      aria-label="Reasoning effort"
      aria-valuemin={0}
      aria-valuemax={2}
      aria-valuenow={i}
      aria-valuetext={EFFORT_NAMES[effort]}
      style={{ "--p": `${p}%`, "--pn": String(p) }}
      onKeyDown={onKeyDown}
    >
      <div class="es-tr" onPointerDown={onTrackDown}>
        <i class="es-fill" />
        {EFFORT_KEYS.map((_, k) => <span key={k} class={`es-tick ${k <= i ? "on" : ""}`} style={{ left: `${k * 50}%` }} />)}
        <span class="es-th" />
      </div>
      <div class="es-lb">
        {EFFORT_KEYS.map((k) => (
          <button key={k} type="button" class={k === effort ? "on" : ""} data-effi={k} onClick={() => set(k)}>{EFFORT_NAMES[k]}</button>
        ))}
      </div>
      <p class="es-d">{EFFORT_DESC[effort]}</p>
    </div>
  );
}

// Makes a connection the default for new chats, as the model picker did; the system dialog may refuse.
async function chooseDefault(mc: ModelConnectionView, close: () => void): Promise<void> {
  if (mc.isDefault) return close();
  try {
    const res = await desktopAPI.setDefaultModel({ connectionId: mc.id });
    await refreshSettings();
    void refreshConversations();
    if (res.updated) {
      toast(`New chats now use ${mc.label} (${mc.modelId}).`);
      close();
    } else {
      toast("Default unchanged. The switch was canceled in the system dialog.");
    }
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

function ModelRow({ mc, onChoose }: { mc: ModelConnectionView; onChoose: () => void }) {
  const settings = useStore(store, (s) => s.settings);
  const d = describeConnection(settings, mc);
  return (
    <button type="button" class={`pi mdl${mc.isDefault ? " on" : ""}`} onClick={onChoose}>
      <span class="mdl-i"><LogoMark /></span>
      <span class="mdl-t">
        <b>{mc.label}</b>
        <small>{d.scope} · {mc.modelId}</small>
      </span>
      {mc.isDefault && <span class="ck"><IOk size={13} /></span>}
    </button>
  );
}

// Explain only keeps this chat to reading and explaining; Go stores the switch and the model cannot change it.
function ExplainOnlyRow({ conv }: { conv: ConversationView }) {
  return (
    <button type="button" class="pi" title="While on, the assistant only reads and explains in this chat and makes no payment drafts. A change applies from your next message." onClick={() => void setExplainOnly(conv.id, !conv.explainOnly)}>
      <span>Explain only<small>When enabled, reads and explains without payment drafts.</small></span>
      {conv.explainOnly && <span class="ck"><IOk size={13} /></span>}
    </button>
  );
}

function ModelBody({ conv, close, network = false }: { conv: ConversationView | undefined; close: () => void; network?: boolean }) {
  const models = useStore(store, (s) => s.settings?.models ?? []);
  const rpc = useStore(store, (s) => s.settings?.rpcs.find((r) => r.id === s.settings?.activeRpcId));
  return (
    <div style={{ width: "290px" }}>
      <div class="ph">Model</div>
      {models.length === 0 && <div class="ph" style={{ padding: "10px" }}>No model connections yet.</div>}
      {models.map((mc) => <ModelRow key={mc.id} mc={mc} onChoose={() => void chooseDefault(mc, close)} />)}
      <button type="button" class="pi" onClick={() => { close(); openSettings("assistant"); }}><span>Manage models</span></button>
      {network && <>
        <hr />
        <div class="ph">Network</div>
        <button type="button" class="pi" onClick={() => { close(); openSettings("network"); }}>
          <span>{rpc ? chainName(rpc.chainId) : "Configure network"}<small>Manage network and RPC connections</small></span>
        </button>
      </>}
      <hr />
      <div class="ph">Reasoning effort</div>
      <EffortSlider />
      {conv && !conv.readOnly && (
        <>
          <hr />
          <ExplainOnlyRow conv={conv} />
        </>
      )}
    </div>
  );
}

// #modelBtn: the model chip. Its popover lists the model connections and the reasoning effort slider.
export function ModelButton({ conv, header = false }: { conv: ConversationView | undefined; header?: boolean }) {
  const effort = useEffort();
  const rpc = useStore(store, (s) => s.settings?.rpcs.find((r) => r.id === s.settings?.activeRpcId));
  const asked = useStore(store, (s) => s.pickerOpen);
  const [open, setOpen] = useState(false);
  const btn = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!asked) return;
    setOpen(true);
    setPickerOpen(false);
  }, [asked]);

  return (
    <>
      <button type="button" class={header ? "mobile-model" : "cb"} id="modelBtn" ref={btn} aria-label={header ? "Model and network" : undefined} aria-haspopup="menu" aria-expanded={open} onClick={() => setOpen(!open)}>
        {header ? <><b>Verity</b><small><i /><span id="modelTx">{EFFORT_NAMES[effort]} · {rpc ? chainName(rpc.chainId) : "No network"}</span></small></> : <span id="modelTx">Verity · {EFFORT_NAMES[effort]}</span>}
        <svg class="i" viewBox="0 0 16 16" style={{ width: "12px", height: "12px" }} aria-hidden="true"><path d="m5 6 3-3 3 3M5 10l3 3 3-3" /></svg>
      </button>
      <Popover anchor={btn.current} open={open} onClose={() => setOpen(false)} place={header ? "below" : "above"} align="right" cls={header ? "mobile-model-pop" : ""}>
        <ModelBody conv={conv} close={() => setOpen(false)} network={header} />
      </Popover>
    </>
  );
}
