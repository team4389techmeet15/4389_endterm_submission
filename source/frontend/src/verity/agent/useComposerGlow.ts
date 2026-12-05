import type { RefObject } from "preact";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { reducedMotion } from "../motion";

// The reference's placeholder text and the suggestions that cycle in the empty box.
export const PLACEHOLDER = "Ask Verity to send, check or explain anything on-chain…";
const TIPS = [
  "Send 0.05 ETH to vitalik.eth",
  "What's my portfolio worth?",
  "Send money to Carol",
  "Show my transaction history",
  "Is gas cheap right now?",
  "Pay 25 USDC to Bob",
];
const TIP_MS = 4200;
const SNAP_MS = 400;

// The reference's glowText: restarts the light reveal on the placeholder text from x.
function glowText(el: HTMLElement | null, x?: string): void {
  if (!el || reducedMotion()) return;
  if (x != null) el.style.setProperty("--gx", x);
  el.classList.remove("run");
  void el.offsetWidth;
  el.classList.add("run");
}

// The reference's textEnd: the width the placeholder text takes, where the reveal ends.
function textEnd(el: HTMLElement): string {
  const r = document.createRange();
  r.selectNodeContents(el);
  return `${Math.round(Math.min(r.getBoundingClientRect().width, el.clientWidth))}px`;
}

// Keeps the message box on whole device pixels, as the reference does, so its 1px border stays even.
function useSnapToPixels(comp: RefObject<HTMLElement>): void {
  useEffect(() => {
    const el = comp.current;
    if (!el) return;
    let lx = 0;
    let ly = 0;
    const snap = () => {
      const d = window.devicePixelRatio || 1;
      const r = el.getBoundingClientRect();
      const x = r.left - lx;
      const y = r.top - ly;
      const nx = Math.round(x * d) / d - x;
      const ny = Math.round(y * d) / d - y;
      if (Math.abs(nx - lx) > 0.001 || Math.abs(ny - ly) > 0.001) {
        lx = nx;
        ly = ny;
        el.style.translate = `${nx}px ${ny}px`;
      }
    };
    window.addEventListener("resize", snap);
    const observer = new ResizeObserver(snap);
    observer.observe(document.body);
    const timer = window.setInterval(snap, SNAP_MS);
    const frame = window.requestAnimationFrame(snap);
    return () => {
      window.removeEventListener("resize", snap);
      observer.disconnect();
      window.clearInterval(timer);
      window.cancelAnimationFrame(frame);
    };
  }, []);
}

export interface ComposerGlow {
  placeholder: string;
  tip: boolean;
  glow: () => void;
  onGlowEnd: (e: AnimationEvent) => void;
}

// The reference's placeholder glow: suggestions that cycle while the box is idle, and the light reveal on focus.
export function useComposerGlow(opts: {
  comp: RefObject<HTMLElement>;
  gt: RefObject<HTMLElement>;
  base: string;
  voiceText: string | null;
  idle: boolean;
}): ComposerGlow {
  const { comp, gt, base, voiceText, idle } = opts;
  const [tip, setTip] = useState<string | null>(null);
  const tipIndex = useRef(-1);
  const idleRef = useRef(idle);
  idleRef.current = idle;
  useSnapToPixels(comp);

  useEffect(() => {
    const timer = window.setInterval(() => {
      if (document.hidden || !idleRef.current) return;
      tipIndex.current = (tipIndex.current + 1) % TIPS.length;
      setTip(TIPS[tipIndex.current] ?? null);
    }, TIP_MS);
    return () => window.clearInterval(timer);
  }, []);

  useEffect(() => {
    if (voiceText !== null) setTip(null);
  }, [voiceText]);

  const glow = () => {
    if (gt.current) glowText(gt.current, textEnd(gt.current));
  };
  useLayoutEffect(() => {
    if (tip !== null) glow();
  }, [tip]);

  return {
    placeholder: voiceText ?? tip ?? base,
    tip: voiceText === null && tip !== null,
    glow,
    onGlowEnd: (e) => {
      if (e.animationName === "gtRun") (e.currentTarget as HTMLElement).classList.remove("run");
    },
  };
}
