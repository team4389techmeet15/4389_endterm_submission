import { useEffect, useRef, useState } from "preact/hooks";
import type { CardDetails, MetalCardController } from "./metalCard";
import { Logo } from "./icons";

// Renders the design's metal card with the same hover flip and pointer-driven reflections.
export function WalletCard({ details, revealed, onReveal }: {
  details: CardDetails;
  revealed: boolean;
  onReveal: () => void;
}) {
  const host = useRef<HTMLButtonElement>(null);
  const canvas = useRef<HTMLSpanElement>(null);
  const controller = useRef<MetalCardController | null>(null);
  const latest = useRef({ details, revealed });
  latest.current = { details, revealed };
  const [gl, setGL] = useState(false);

  useEffect(() => {
    let active = true;
    void import("./metalCard").then(({ mountMetalCard }) => {
      if (!active || !host.current || !canvas.current) return;
      try {
        controller.current = mountMetalCard(host.current, canvas.current, latest.current.details, () => {
          controller.current?.destroy();
          controller.current = null;
          if (active) setGL(false);
        });
        controller.current.setFace(latest.current.revealed);
        setGL(true);
      } catch {
        canvas.current.replaceChildren();
        setGL(false);
      }
    }).catch(() => { if (active) setGL(false); });
    return () => {
      active = false;
      controller.current?.destroy();
      controller.current = null;
    };
  }, []);

  useEffect(() => controller.current?.setFace(revealed), [revealed]);
  useEffect(() => controller.current?.update(details), [details.blkNet, details.blkV, details.model]);

  return (
    <button type="button" ref={host} class={`mcard wallet-metal${gl ? " gl" : ""}${revealed ? " face-up" : ""}`}
      aria-label={revealed ? "Hide wallet balance" : "Reveal wallet balance"} aria-pressed={revealed}
      onPointerEnter={(e) => { if (e.pointerType !== "touch" && window.matchMedia("(hover: hover)").matches) onReveal(); }}
      onPointerMove={(e) => {
        if (e.pointerType === "touch") return;
        const r = e.currentTarget.getBoundingClientRect();
        controller.current?.setPointer((e.clientX - r.left) / r.width * 2 - 1, (e.clientY - r.top) / r.height * 2 - 1);
      }}
      onPointerLeave={() => controller.current?.setPointer(0, 0)}
      onClick={(e) => { if (e.detail === 0 || !window.matchMedia("(hover: hover)").matches) onReveal(); }}>
      <span class="mc-gl" ref={canvas} aria-hidden="true" />
      <span class="wallet-metal-inner" aria-hidden="true">
        <span class="mc-fb wallet-metal-back"><Logo /><span>VERITY</span></span>
        <span class="mc-fb wallet-metal-front">
          <span class="mc-r"><span class="mc-brand">Verity</span><span class="mc-net">{details.blkNet}</span></span>
          <span class="mc-r"><span><small>Block</small><b>{details.blkV}</b></span><span><small>Model</small><b>{details.model}</b></span></span>
          <span class="mc-r"><span>VERITY USER</span><Logo /></span>
        </span>
      </span>
    </button>
  );
}
