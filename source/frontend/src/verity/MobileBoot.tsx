import { useEffect, useState } from "preact/hooks";
import { Logo } from "./icons";

// Keeps the reference's logo entrance visible before fading into the loaded app.
export function MobileBoot({ loading }: { loading: boolean }) {
  const [entered, setEntered] = useState(false);
  const [hidden, setHidden] = useState(false);
  const reduced = matchMedia("(prefers-reduced-motion: reduce)").matches;
  useEffect(() => {
    const timer = window.setTimeout(() => setEntered(true), reduced ? 200 : 1600);
    return () => clearTimeout(timer);
  }, [reduced]);
  const leaving = entered && !loading;
  useEffect(() => {
    if (!leaving) return;
    const timer = window.setTimeout(() => setHidden(true), reduced ? 0 : 520);
    return () => clearTimeout(timer);
  }, [leaving, reduced]);
  if (hidden) return null;
  return <div class={`mobile-boot${leaving ? " leaving" : ""}`} role="status" aria-label="Starting Verity" aria-busy={loading}>
    <div class="mobile-boot-glow" aria-hidden="true"><i /><i /></div>
    <div class="mobile-boot-logo"><Logo /></div>
  </div>;
}
