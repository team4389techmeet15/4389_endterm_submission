import { useLayoutEffect, useRef, useState } from "preact/hooks";
import { paymentWave } from "./paymentWave";

// Requires a continuous pointer or keyboard hold before opening native wallet confirmation.
export function HoldButton({ disabled, onConfirm, label = "Hold to confirm" }: { disabled: boolean; label?: string; onConfirm: () => void }) {
  const [pressing, setPressing] = useState(false);
  const button = useRef<HTMLButtonElement>(null);
  const completed = useRef(false);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const input = useRef<"pointer" | "key" | null>(null);
  const confirm = useRef(onConfirm);
  confirm.current = onConfirm;

  function cancel(): void {
    if (timer.current !== null) clearTimeout(timer.current);
    timer.current = null;
    input.current = null;
    setPressing(false);
  }

  function start(mode: "pointer" | "key"): void {
    if (disabled || timer.current !== null || completed.current) return;
    input.current = mode;
    setPressing(true);
    timer.current = setTimeout(() => {
      completed.current = true;
      setPressing(false);
      if (button.current) paymentWave(button.current);
      confirm.current();
    }, 1000);
  }

  useLayoutEffect(() => { if (disabled) cancel(); else completed.current = false; }, [disabled]);
  useLayoutEffect(() => () => { if (timer.current !== null) clearTimeout(timer.current); }, []);

  return <button ref={button} type="button" class={`hold review-hold${pressing ? " pressing" : ""}`} disabled={disabled}
    aria-label="Continue to wallet" aria-description="Hold Space, Enter, or the pointer for one second to confirm. Your wallet still needs to approve."
    onPointerDown={(e) => {
      if (e.button !== 0 || disabled) return;
      e.preventDefault();
      e.currentTarget.focus();
      e.currentTarget.setPointerCapture(e.pointerId);
      start("pointer");
    }}
    onPointerMove={(e) => {
      if (input.current !== "pointer") return;
      const box = e.currentTarget.getBoundingClientRect();
      if (e.clientX < box.left || e.clientX > box.right || e.clientY < box.top || e.clientY > box.bottom) cancel();
    }}
    onPointerUp={() => { if (input.current === "pointer") cancel(); }} onPointerCancel={() => { if (input.current === "pointer") cancel(); }} onPointerLeave={() => { if (input.current === "pointer") cancel(); }} onLostPointerCapture={() => { if (input.current === "pointer") cancel(); }} onBlur={cancel}
    onKeyDown={(e) => {
      if (e.key === " " || e.key === "Enter") { e.preventDefault(); if (!e.repeat) start("key"); }
      if (e.key === "Escape") cancel();
    }}
    onKeyUp={(e) => { if (e.key === " " || e.key === "Enter") { e.preventDefault(); cancel(); } }}
    onClick={(e) => e.preventDefault()}>
    <svg class="ring" viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="7" /><circle class="pr" cx="8" cy="8" r="7" /></svg>
    <span>{pressing ? "Keep holding…" : label}</span>
  </button>;
}
