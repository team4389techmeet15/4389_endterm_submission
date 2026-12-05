import type { RefObject } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { BridgeError, desktopAPI, subscribeAppNotices, type VoiceEngineID, type VoiceEngineInfo, type VoiceState } from "../../bridge/api";
import { toast } from "../../state/app";

// One engine is used, picked automatically: Apple's new speech API on macOS 26 and later, else the older Apple API.
const ENGINE_PREFERENCE: VoiceEngineID[] = ["apple-new-en-US", "apple-en-US"];
export const VOICE_TIP = "Say “ether” for ETH.";
const LISTENING_TEXT = "Listening… your words appear here";

function pickEngine(engines: VoiceEngineInfo[]): VoiceEngineInfo | undefined {
  const ranked = ENGINE_PREFERENCE.map((id) => engines.find((e) => e.id === id)).filter((e): e is VoiceEngineInfo => !!e);
  return ranked.find((e) => e.available) ?? ranked[0];
}

export interface VoiceResult {
  text: string;
  changes: { from: string; to: string }[];
}

// The reference's vLoop/vKick: --lvl follows the voice level with a fast attack and a slow release. Go sends no audio level, so a heard word lifts it and it then decays.
function useVoiceLevel(comp: RefObject<HTMLElement>): (on: boolean, bump?: number) => void {
  const state = useRef({ on: false, target: 0, lvl: 0, raf: 0 });

  const loop = () => {
    const v = state.current;
    v.target = v.on ? v.target * 0.96 : 0;
    v.lvl += (v.target - v.lvl) * (v.target > v.lvl ? 0.2 : 0.06);
    comp.current?.style.setProperty("--lvl", v.lvl.toFixed(3));
    if (v.on || v.lvl > 0.004) {
      v.raf = requestAnimationFrame(loop);
    } else {
      comp.current?.style.setProperty("--lvl", "0");
      v.raf = 0;
    }
  };

  useEffect(() => () => cancelAnimationFrame(state.current.raf), []);

  return (on, bump) => {
    const v = state.current;
    v.on = on;
    if (bump !== undefined) v.target = bump;
    if (!v.raf) v.raf = requestAnimationFrame(loop);
  };
}

export interface Voice {
  listening: boolean;
  busy: boolean;
  placeholder: string | null;
  title: string;
  toggle: () => void;
}

// Voice input for the message box (DA-58). Audio is captured and transcribed on this Mac; a transcript only fills the box.
// base is the text before speaking, which a partial or final transcript is added to.
export function useVoice(opts: {
  comp: RefObject<HTMLElement>;
  disabled: boolean;
  onText: (text: string, final?: VoiceResult) => void;
  onCancel: () => void;
}): Voice {
  const { comp, disabled } = opts;
  const [engine, setEngine] = useState<VoiceEngineInfo | null>(null);
  const [state, setState] = useState<VoiceState>("idle");
  const [starting, setStarting] = useState(false);
  const session = useRef(0);
  const enginesRef = useRef<VoiceEngineInfo[]>([]);
  const cb = useRef(opts);
  cb.current = opts;
  const setLevel = useVoiceLevel(comp);

  const refresh = () => {
    desktopAPI
      .getVoiceStatus()
      .then((st) => {
        enginesRef.current = st.engines;
        setEngine(pickEngine(st.engines) ?? null);
      })
      .catch(() => setEngine(null));
  };

  useEffect(() => {
    refresh();
    return subscribeAppNotices((notice) => {
      if (notice.kind !== "voice.event") return;
      const ev = notice.payload;
      if (ev.session < session.current) return;
      session.current = ev.session;
      if (ev.type === "state" && ev.state) {
        setStarting(false);
        setState(ev.state);
        setLevel(ev.state === "listening", ev.state === "listening" ? 0.4 : undefined);
        if (ev.state === "idle") cb.current.onCancel();
      } else if (ev.type === "partial") {
        cb.current.onText(ev.text ?? "");
        setLevel(true, 0.7);
      } else if (ev.type === "final") {
        if (ev.text) cb.current.onText(ev.text, { text: ev.text, changes: ev.changes ?? [] });
        else toast("Nothing was heard. Try again a little closer to the microphone.", "error");
      } else if (ev.type === "error") {
        setStarting(false);
        setLevel(false);
        cb.current.onCancel();
        toast(ev.message ?? "Voice input failed.", "error");
        refresh();
      }
    });
  }, []);

  async function toggle(): Promise<void> {
    if (state !== "listening" && (disabled || starting || state === "transcribing")) return;
    try {
      if (state === "listening") {
        await desktopAPI.stopVoice();
        return;
      }
      if (!engine?.available) {
        toast(engine?.reason ?? "Voice input is not available on this Mac.", "error");
        return;
      }
      setStarting(true);
      await desktopAPI.startVoice(engine.id);
    } catch (err) {
      setStarting(false);
      setState("idle");
      toast(err instanceof BridgeError ? err.message : "Voice input failed.", "error");
    }
  }

  const listening = state === "listening";
  const listeningRef = useRef(listening);
  listeningRef.current = listening;
  useEffect(() => () => {
    if (listeningRef.current) desktopAPI.stopVoice().catch(() => undefined);
  }, []);
  return {
    busy: starting || state === "transcribing",
    title: listening ? "Stop and transcribe" : starting ? "Starting the microphone…" : `Voice input. ${VOICE_TIP}`,
    listening,
    placeholder: listening ? LISTENING_TEXT : null,
    toggle: () => void toggle(),
  };
}
