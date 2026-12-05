import { useEffect, useState } from "preact/hooks";

const PHONE_LAYOUT = "(max-width: 700px), (max-width: 1000px) and (pointer: coarse)";

// Tracks the phone layout as the window changes size or orientation.
export function useMobileLayout(): boolean {
  const [mobile, setMobile] = useState(() => matchMedia(PHONE_LAYOUT).matches);
  useEffect(() => {
    const query = matchMedia(PHONE_LAYOUT);
    const update = () => setMobile(query.matches);
    query.addEventListener("change", update);
    return () => query.removeEventListener("change", update);
  }, []);
  return mobile;
}

// Keeps phone controls above the on-screen keyboard in the native web view.
export function useMobileViewport(): void {
  const mobile = useMobileLayout();
  useEffect(() => {
    const viewport = window.visualViewport;
    if (!mobile || !viewport) return;
    const root = document.documentElement;
    const update = () => {
      root.style.setProperty("--phone-height", `${viewport.height}px`);
      if (window.innerHeight - viewport.height > 100) root.style.setProperty("--keyboard-bottom", "0px");
      else root.style.removeProperty("--keyboard-bottom");
    };
    update();
    viewport.addEventListener("resize", update);
    return () => {
      viewport.removeEventListener("resize", update);
      root.style.removeProperty("--phone-height");
      root.style.removeProperty("--keyboard-bottom");
    };
  }, [mobile]);
}
