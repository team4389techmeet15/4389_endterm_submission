import { render, type ComponentChildren } from "preact";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";

// The reference keeps one popover open at a time; opening one closes the other.
let closeOpen: (() => void) | null = null;
// Content stays for the exit motion (.pop transform .22s, the longer of its two transitions), then unmounts.
const EXIT_MS = 220;

export interface PopoverProps {
  anchor: HTMLElement | null;
  open: boolean;
  onClose: () => void;
  place?: "below" | "above";
  align?: "left" | "right";
  cls?: string;
  children?: ComponentChildren;
}

// Places the popover next to its anchor and inside the window, as the reference's openPop does.
function placePopover(el: HTMLElement, anchor: HTMLElement, place: "below" | "above", align: "left" | "right"): void {
  const r = anchor.getBoundingClientRect();
  const w = el.offsetWidth;
  const h = el.offsetHeight;
  const viewport = window.visualViewport;
  const topEdge = (viewport?.offsetTop ?? 0) + 8;
  const bottomEdge = (viewport ? viewport.offsetTop + viewport.height : window.innerHeight) - 8;
  let top = place === "above" ? r.top - h - 8 : r.bottom + 8;
  if (place === "below" && top + h > bottomEdge) top = r.top - h - 8;
  top = Math.max(topEdge, Math.min(top, bottomEdge - h));
  let left = align === "right" ? r.right - w : r.left;
  left = Math.max(8, Math.min(window.innerWidth - w - 8, left));
  el.style.left = `${left}px`;
  el.style.top = `${top}px`;
  el.style.transformOrigin = `${align === "right" ? "right" : "left"} ${place === "above" ? "bottom" : "top"}`;
}

// Keeps a host element at the end of <body>, outside the app frame, so no animated ancestor moves the fixed popover.
function useBodyHost(): HTMLElement {
  const [host] = useState(() => document.createElement("div"));
  useLayoutEffect(() => {
    document.body.appendChild(host);
    return () => {
      render(null, host);
      host.remove();
    };
  }, []);
  return host;
}

// The reference's #pop: positioned at its anchor, it fades in on the next frame and out on close.
export function Popover({ anchor, open, onClose, place = "below", align = "left", cls = "", children }: PopoverProps) {
  const host = useBodyHost();
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  const [shown, setShown] = useState(false);
  const [kept, setKept] = useState(open);
  const last = useRef<ComponentChildren>(null);
  if (open) last.current = children;

  useLayoutEffect(() => {
    render(
      <div class={`pop ${cls}${shown ? " open" : ""}`} id={open ? "pop" : undefined} role="menu" inert={!open} aria-hidden={!open}>
        {open || kept ? last.current : null}
      </div>,
      host,
    );
  });

  useLayoutEffect(() => {
    if (!open) {
      setShown(false);
      const t = window.setTimeout(() => setKept(false), EXIT_MS);
      return () => window.clearTimeout(t);
    }
    setKept(true);
    const close = () => closeRef.current();
    if (closeOpen && closeOpen !== close) closeOpen();
    closeOpen = close;
    const el = host.firstElementChild as HTMLElement | null;
    if (el && anchor) placePopover(el, anchor, place, align);
    const frame = window.requestAnimationFrame(() => setShown(true));
    return () => {
      window.cancelAnimationFrame(frame);
      if (closeOpen === close) closeOpen = null;
    };
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const down = (e: PointerEvent) => {
      const t = e.target as Node;
      if (!host.contains(t) && !anchor?.contains(t)) closeRef.current();
    };
    const resize = () => closeRef.current();
    const key = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !e.defaultPrevented) {
        e.preventDefault();
        closeRef.current();
        anchor?.focus({ preventScroll: true });
      }
    };
    document.addEventListener("pointerdown", down);
    window.addEventListener("resize", resize);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("pointerdown", down);
      window.removeEventListener("resize", resize);
      document.removeEventListener("keydown", key);
    };
  }, [open, anchor]);

  return null;
}
