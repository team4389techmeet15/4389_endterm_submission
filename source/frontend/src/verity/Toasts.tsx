import { useLayoutEffect, useRef, useState } from "preact/hooks";
import { useStore } from "../lib/store";
import { dismissToast, expandToast, store, type Toast } from "../state/app";
import { IOk, IWarn, IX } from "./icons";

// One toast: icon, one line of text, then its action. A text longer than the line offers See more,
// which shows it whole and keeps the toast up. Action, error and expanded toasts keep a close button.
function ToastItem({ t }: { t: Toast }) {
  const warn = t.tone === "error";
  const text = useRef<HTMLSpanElement>(null);
  const [cut, setCut] = useState(false);
  useLayoutEffect(() => {
    const el = text.current;
    setCut(!!el && !t.expanded && el.scrollWidth > el.clientWidth + 1);
  }, [t.text, t.expanded]);
  return (
    <div class={`toast${warn ? " w" : ""}${t.leaving ? " out" : ""}${t.expanded ? " open" : ""}`}>
      <span class="ti">{warn ? <IWarn size={12} /> : <IOk size={12} />}</span>
      <span class="tx" ref={text}>{t.text}</span>
      {cut && (
        <button type="button" class="more" onClick={() => expandToast(t.id)}>
          See more
        </button>
      )}
      {t.action && (
        <button type="button" onClick={() => { t.action?.run(); dismissToast(t.id, true); }}>
          {t.action.label}
        </button>
      )}
      {(t.action || warn || t.expanded) && (
        <button type="button" class="x" aria-label="Dismiss notification" onClick={() => dismissToast(t.id)}>
          <IX size={10} />
        </button>
      )}
    </div>
  );
}

// The stack of toasts at the top centre of the window.
export function Toasts() {
  const toasts = useStore(store, (s) => s.toasts);
  return (
    <div class="toasts" id="toasts" role="status" aria-live="polite">
      {toasts.map((t) => <ToastItem key={t.id} t={t} />)}
    </div>
  );
}
