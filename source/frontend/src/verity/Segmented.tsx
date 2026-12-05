import { useEffect, useLayoutEffect, useRef } from "preact/hooks";

export interface SegItem {
  id: string;
  label: string;
}

// Moves the sliding .sind under the selected button, as the reference's segSync does.
function syncIndicator(root: HTMLElement, instant: boolean): void {
  const on = root.querySelector<HTMLElement>("button.on");
  const ind = root.querySelector<HTMLElement>(".sind");
  if (!ind) return;
  if (!on) {
    ind.style.opacity = "0";
    return;
  }
  if (instant) ind.style.transition = "none";
  ind.style.opacity = "1";
  ind.style.width = `${on.offsetWidth}px`;
  ind.style.transform = `translateX(${on.offsetLeft}px)`;
  if (instant) {
    void ind.offsetWidth;
    ind.style.transition = "";
  }
}

// The reference's .seg control: a row of buttons with an indicator that slides to the chosen one.
export function Segmented({ items, value, onChange, cls = "" }: { items: SegItem[]; value: string; onChange: (id: string) => void; cls?: string }) {
  const ref = useRef<HTMLDivElement>(null);
  const placed = useRef(false);

  useLayoutEffect(() => {
    if (!ref.current) return;
    syncIndicator(ref.current, !placed.current);
    placed.current = true;
  }, [value, items]);

  useEffect(() => {
    const resize = () => ref.current && syncIndicator(ref.current, true);
    window.addEventListener("resize", resize);
    return () => window.removeEventListener("resize", resize);
  }, []);

  return (
    <div class={`seg ${cls}`} ref={ref}>
      <span class="sind" />
      {items.map((it) => (
        <button type="button" key={it.id} data-v={it.id} class={it.id === value ? "on" : ""} onClick={() => onChange(it.id)}>
          {it.label}
        </button>
      ))}
    </div>
  );
}
