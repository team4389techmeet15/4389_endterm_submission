import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI } from "../../bridge/api";
import { Popover } from "../Popover";

// Shows a tap prompt while the registered Shortcuts automation supplies the request.
export function ShortcutCardButton({ disabled }: { disabled: boolean }) {
  const [enabled, setEnabled] = useState(import.meta.env.MODE === "mobile");
  const [open, setOpen] = useState(false);
  const button = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    void desktopAPI.ping().then((status) => setEnabled(status.platform === "ios"), () => undefined);
  }, []);
  if (!enabled) return null;
  return <>
    <button type="button" class="cb icon" ref={button} aria-label="Tap card with Shortcuts" title="Tap card with Shortcuts"
      aria-haspopup="dialog" aria-expanded={open} disabled={disabled} onClick={() => setOpen(!open)}>
      <svg class="i" viewBox="0 0 16 16" aria-hidden="true"><path d="M3 6a3 3 0 0 1 0 4M6 4a6 6 0 0 1 0 8M9 2a9 9 0 0 1 0 12" /></svg>
    </button>
    <Popover anchor={button.current} open={open} onClose={() => setOpen(false)} place="above" align="right">
      <div class="shortcut-card-sheet" role="dialog" aria-label="Tap card">
        <div class="shortcut-card-art" aria-hidden="true"><svg viewBox="0 0 80 72"><rect x="30" y="9" width="29" height="52" rx="6" /><path d="M40 15h9M20 25a20 20 0 0 0 0 22M12 18a29 29 0 0 0 0 36" /><rect x="48" y="34" width="23" height="29" rx="3" /></svg></div>
        <p role="status">Tap your registered card near the top of your iPhone.</p>
        <p>Your Shortcuts automation opens its saved payment request in Verity. Review the details before holding to confirm.</p>
        <p>Set up the card once in Shortcuts → Automation → NFC. The URL comes from the automation; this prompt does not read the card’s contents.</p>
        <button type="button" class="pi" onClick={() => setOpen(false)}>Cancel</button>
      </div>
    </Popover>
  </>;
}
