import { useEffect, useRef } from "preact/hooks";

// Reports the reduced-motion preference, as the reference's RM constant does.
export function reducedMotion(): boolean {
  return window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

// Runs fn on every animation frame while active; the loop stops on unmount or when active turns false.
export function useRaf(fn: (now: number) => void, active = true): void {
  const fnRef = useRef(fn);
  fnRef.current = fn;
  useEffect(() => {
    if (!active) {
      return;
    }
    let id = window.requestAnimationFrame(function step(now) {
      fnRef.current(now);
      id = window.requestAnimationFrame(step);
    });
    return () => window.cancelAnimationFrame(id);
  }, [active]);
}

type StartViewTransition = (cb: () => void) => unknown;

// Runs fn inside a view transition that reveals a circle from the pointer, as the reference's setTheme does.
// Without the API, without a pointer event, or under reduced motion, fn runs at once.
export function viewTransition(fn: () => void, ev?: { clientX?: number; clientY?: number }): void {
  const start = (document as Document & { startViewTransition?: StartViewTransition }).startViewTransition;
  if (!ev || !start || reducedMotion()) {
    fn();
    return;
  }
  const x = ev.clientX ?? window.innerWidth / 2;
  const y = ev.clientY ?? window.innerHeight / 2;
  const r = Math.hypot(Math.max(x, window.innerWidth - x), Math.max(y, window.innerHeight - y));
  const st = document.documentElement.style;
  st.setProperty("--vx", `${x}px`);
  st.setProperty("--vy", `${y}px`);
  st.setProperty("--vr", `${r}px`);
  start.call(document, fn);
}
