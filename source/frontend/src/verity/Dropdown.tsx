import { useEffect, useRef, useState } from "preact/hooks";
import { IChev, IOk } from "./icons";

export interface DropdownOption {
  id: string;
  label: string;
}

// The reference's ddHTML: a .dd button that opens a .ddm menu of options with a check on the chosen one.
export function Dropdown({ options, value, onPick, label }: { options: DropdownOption[]; value: string; onPick: (id: string) => void; label?: string }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    const click = (e: MouseEvent) => !ref.current?.contains(e.target as Node) && setOpen(false);
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      setOpen(false);
      trigger.current?.focus({ preventScroll: true });
    };
    document.addEventListener("click", click);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("click", click);
      document.removeEventListener("keydown", key);
    };
  }, [open]);

  const current = options.find((o) => o.id === value);
  return (
    <div class={`dd${open ? " open" : ""}`} ref={ref}>
      <button type="button" class="ddb" ref={trigger} aria-label={label} aria-expanded={open} onClick={() => setOpen(!open)}>
        <span>{current?.label}</span>
        <IChev />
      </button>
      <div class="ddm" inert={!open} aria-hidden={!open}>
        {options.map((o) => (
          <button
            type="button"
            key={o.id}
            data-ddv={o.id}
            class={o.id === value ? "on" : ""}
            onClick={() => {
              setOpen(false);
              onPick(o.id);
              trigger.current?.focus({ preventScroll: true });
            }}
          >
            {o.label}
            <span class="ck"><IOk size={12} /></span>
          </button>
        ))}
      </div>
    </div>
  );
}
