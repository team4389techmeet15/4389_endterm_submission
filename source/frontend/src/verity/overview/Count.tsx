import type { JSX } from "preact";
import { useLayoutEffect, useRef } from "preact/hooks";
import { reducedMotion } from "../motion";

interface CountProps {
  to: number;
  fmt: (n: number) => string;
  dur?: number;
  from?: number;
  id?: string;
  cls?: string;
  style?: JSX.CSSProperties;
}

// The reference's tween(): counts the text from its last value to `to` with a quartic ease-out.
export function Count({ to, fmt, dur = 900, from, id, cls, style }: CountProps) {
  const el = useRef<HTMLSpanElement>(null);
  const shown = useRef(0);
  const first = useRef(true);

  useLayoutEffect(() => {
    const node = el.current;
    if (!node) return;
    const f0 = first.current && from !== undefined ? from : shown.current;
    first.current = false;
    shown.current = to;
    if (reducedMotion()) {
      node.textContent = fmt(to);
      return;
    }
    const t0 = performance.now();
    let id2 = 0;
    const step = (t: number) => {
      const k = Math.min(1, (t - t0) / dur);
      const e = 1 - Math.pow(1 - k, 4);
      node.textContent = fmt(f0 + (to - f0) * e);
      if (k < 1) id2 = requestAnimationFrame(step);
    };
    id2 = requestAnimationFrame(step);
    return () => cancelAnimationFrame(id2);
  }, [to]);

  return <span id={id} class={cls} style={style} ref={el}>{fmt(from ?? 0)}</span>;
}
