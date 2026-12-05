import { LOGO_PATHS, LOGO_VIEWBOX } from "./logo";
import { useEffect, useRef, useState } from "preact/hooks";
import type { ComponentChildren } from "preact";
import mobileMark from "../assets/mobile-mark.png";
import { useMobileLayout } from "./useMobileLayout";

// The reference's stroke icon frame: svg.i, with an optional size and stroke width as its `sv()` helper sets them.
export function Svg({ size, stroke, children }: { size?: number | undefined; stroke?: number | undefined; children: ComponentChildren }) {
  const style = size ? { width: `${size}px`, height: `${size}px`, strokeWidth: stroke ?? 1.5 } : undefined;
  return (
    <svg class="i" viewBox="0 0 16 16" style={style} aria-hidden="true">
      {children}
    </svg>
  );
}

type Sized = { size?: number | undefined };

export const IHome = ({ size }: Sized) => <Svg size={size}><path d="M2.5 7.2 8 2.5l5.5 4.7v6.3H9.8V10H6.2v3.5H2.5Z" /></Svg>;
export const IOverview = ({ size }: Sized) => (
  <Svg size={size}><rect x="2" y="2.5" width="12" height="9" rx="1.5" /><path d="M5 14h6M8 11.5V14M5 8.5V7M8 8.5V5M11 8.5V6.2" /></Svg>
);
export const IShield = ({ size }: Sized) => (
  <Svg size={size}><path d="M8 1.8 3 3.8v3.7c0 3 2.1 5.4 5 6.7 2.9-1.3 5-3.7 5-6.7V3.8Z" /><path d="m5.8 8 1.6 1.6 2.9-3.2" /></Svg>
);
export const IUsers = ({ size }: Sized) => (
  <Svg size={size}><circle cx="6" cy="5.5" r="2.5" /><path d="M1.8 13.5a4.2 4.2 0 0 1 8.4 0M10.5 3.2a2.4 2.4 0 0 1 0 4.6M12 13.5a4.2 4.2 0 0 0-1.6-3.3" /></Svg>
);
export const IPerson = ({ size = 20 }: Sized) => (
  <svg width={size} height={size} viewBox="0 0 24 24" aria-hidden="true">
    <circle cx="12" cy="8" r="4" fill="currentColor" />
    <path d="M4 20c0-4.2 3.2-7 8-7s8 2.8 8 7" fill="currentColor" />
  </svg>
);
export const IWallet = ({ size }: Sized) => (
  <Svg size={size}>
    <path d="M12.5 5.2V4A1.2 1.2 0 0 0 11.3 2.8H4A1.2 1.2 0 0 0 2.8 4v8A1.2 1.2 0 0 0 4 13.2h8A1.2 1.2 0 0 0 13.2 12V6.4A1.2 1.2 0 0 0 12 5.2H4" />
    <circle cx="10.6" cy="9.2" r=".6" fill="currentColor" />
  </Svg>
);
export const ISettingsCog = () => (
  <Svg>
    <circle cx="8" cy="8" r="2" />
    <path d="M13 9.6a1 1 0 0 0 .2 1.1l.1.1a1.3 1.3 0 1 1-1.8 1.8l-.1-.1a1 1 0 0 0-1.1-.2 1 1 0 0 0-.6 1v.1a1.3 1.3 0 1 1-2.6 0v-.1a1 1 0 0 0-.7-.9 1 1 0 0 0-1.1.2l-.1.1a1.3 1.3 0 1 1-1.8-1.8l.1-.1a1 1 0 0 0 .2-1.1 1 1 0 0 0-.9-.6h-.1a1.3 1.3 0 1 1 0-2.6h.1a1 1 0 0 0 .9-.7 1 1 0 0 0-.2-1.1l-.1-.1a1.3 1.3 0 1 1 1.8-1.8l.1.1a1 1 0 0 0 1.1.2h0a1 1 0 0 0 .6-.9v-.1a1.3 1.3 0 1 1 2.6 0v.1a1 1 0 0 0 .6.9 1 1 0 0 0 1.1-.2l.1-.1a1.3 1.3 0 1 1 1.8 1.8l-.1.1a1 1 0 0 0-.2 1.1v0a1 1 0 0 0 .9.6h.1a1.3 1.3 0 1 1 0 2.6h-.1a1 1 0 0 0-.9.6Z" />
  </Svg>
);
export const IGear = ({ size }: Sized) => (
  <Svg size={size}><circle cx="8" cy="8" r="2" /><path d="M8 1.5v2M8 12.5v2M1.5 8h2M12.5 8h2M3.4 3.4l1.4 1.4M11.2 11.2l1.4 1.4M3.4 12.6l1.4-1.4M11.2 4.8l1.4-1.4" /></Svg>
);
export const IChat = () => <Svg size={16}><path d="M2.5 3.5h11v7.5H8l-3 2.5V11H2.5Z" /></Svg>;
export const IPlus = ({ size }: Sized) => <Svg size={size}><path d="M8 3.5v9M3.5 8h9" /></Svg>;
export const ISend = () => <Svg size={16}><path d="M14 2 7 9M14 2l-4.5 12L7 9 2 6.5Z" /></Svg>;
export const IGas = () => (
  <Svg size={16}><path d="M3 13.5V3.5A1 1 0 0 1 4 2.5h5a1 1 0 0 1 1 1v10M2 13.5h9M10 6h1.5a1 1 0 0 1 1 1v4a1 1 0 0 0 2 0V5.5L12.5 3.5M4.8 5h3.4" /></Svg>
);
export const IDownload = () => <Svg size={14}><path d="M8 2.5v7.5M5 7l3 3 3-3M3 13h10" /></Svg>;
export const IMoon = () => <Svg size={16}><path d="M13.2 9.8A5.6 5.6 0 0 1 6.2 2.8a5.6 5.6 0 1 0 7 7Z" /></Svg>;
export const IClock = () => <Svg size={16}><circle cx="8" cy="8" r="6" /><path d="M8 4.8V8l2.2 1.4" /></Svg>;
export const IHelp = ({ size }: Sized) => (
  <Svg size={size}><circle cx="8" cy="8" r="6" /><path d="M6.3 6.2a1.8 1.8 0 1 1 2.5 1.7c-.5.2-.8.6-.8 1.1v.4" /><circle cx="8" cy="11.4" r=".5" fill="currentColor" /></Svg>
);
export const IOut = () => <Svg size={16}><path d="M6 2.5H3.5v11H6M10.5 5l3 3-3 3M13.5 8H6.5" /></Svg>;
export const IChev = () => <Svg size={12} stroke={1.8}><path d="m4 6 4 4 4-4" /></Svg>;
export const IOk = ({ size = 11 }: Sized) => <Svg size={size} stroke={2.4}><path d="m3.5 8.5 3 3 6-7" /></Svg>;
export const IX = ({ size = 11 }: Sized) => <Svg size={size} stroke={2.2}><path d="m4 4 8 8M12 4l-8 8" /></Svg>;
export const IWarn = ({ size = 11 }: Sized) => <Svg size={size} stroke={2.4}><path d="M8 4v5M8 12h.01" /></Svg>;

let metalLogo: Promise<HTMLCanvasElement> | null = null;

// Shares one rendered chrome snapshot across every logo in the app.
function loadMetalLogo(): Promise<HTMLCanvasElement> {
  return metalLogo ??= import("./metalCard").then(({ paintMetalLogo }) => {
    const canvas = document.createElement("canvas");
    paintMetalLogo(canvas);
    return canvas;
  });
}

// Uses the current reference mark with a vector fallback while its chrome render loads.
export function Logo() {
  const mobile = useMobileLayout();
  const canvas = useRef<HTMLCanvasElement>(null);
  const [ready, setReady] = useState(false);
  useEffect(() => {
    if (mobile) { setReady(false); return; }
    let live = true;
    void loadMetalLogo().then((snapshot) => {
      if (!live || !canvas.current) return;
      canvas.current.width = snapshot.width;
      canvas.current.height = snapshot.height;
      canvas.current.getContext("2d")?.drawImage(snapshot, 0, 0);
      setReady(true);
    }).catch(() => {});
    return () => { live = false; };
  }, [mobile]);
  if (mobile) return <MobileLogo />;
  return <span class={`lg ml metallic-logo${ready ? " ready" : ""}`}>
    <canvas ref={canvas} aria-hidden="true" />
    <svg viewBox={LOGO_VIEWBOX} aria-hidden="true">{LOGO_PATHS.map((path) => <path key={path} d={path} fill="currentColor" />)}</svg>
  </span>;
}

// Renders the mobile reference's landscape mark with a chrome finish.
function MobileLogo() {
  return <span class="lg ml mobile-logo"><img src={mobileMark} alt="" aria-hidden="true" /></span>;
}

// Keeps avatars and model choices on the current mark.
export function LogoMark() {
  return <Logo />;
}

// The reference's shared SVG definitions: the dot pattern, the sweep gradient, the logo and the ETH mark.
export function SvgDefs() {
  return (
    <svg width="0" height="0" style={{ position: "absolute" }} aria-hidden="true">
      <defs>
        <pattern id="dotpat" width="6" height="6" patternUnits="userSpaceOnUse"><circle cx="1" cy="1" r=".7" fill="var(--dot)" /></pattern>
        <linearGradient id="swg" x1="0" x2="1">
          <stop offset="0" stop-color="#1668ff" stop-opacity="0" />
          <stop offset=".6" stop-color="#3d84ff" />
          <stop offset="1" stop-color="#cfe2ff" />
        </linearGradient>
        <symbol id="logo" viewBox={LOGO_VIEWBOX}>
          {LOGO_PATHS.map((path) => <path key={path} fill="currentColor" d={path} />)}
        </symbol>
        <symbol id="eth" viewBox="0 0 24 24">
          <path d="M12 2 5.6 12.3 12 9.4Z" fill="currentColor" fill-opacity=".62" />
          <path d="M12 2l6.4 10.3L12 9.4Z" fill="currentColor" />
          <path d="M5.6 12.3 12 16V9.4Z" fill="currentColor" fill-opacity=".85" />
          <path d="M18.4 12.3 12 16V9.4Z" fill="currentColor" fill-opacity=".62" />
          <path d="M5.6 13.6 12 22v-4.8Z" fill="currentColor" fill-opacity=".62" />
          <path d="M18.4 13.6 12 22v-4.8Z" fill="currentColor" fill-opacity=".9" />
        </symbol>
      </defs>
    </svg>
  );
}

export const ICopy = () => (
  <Svg size={14}>
    <rect x="5" y="5" width="8.5" height="8.5" rx="2" />
    <path d="M10.5 5V3.5A1.5 1.5 0 0 0 9 2H3.5A1.5 1.5 0 0 0 2 3.5V9a1.5 1.5 0 0 0 1.5 1.5H5" />
  </Svg>
);

export const IEye = () => (
  <Svg size={15}><path d="M1.5 8s2.4-4.5 6.5-4.5S14.5 8 14.5 8 12.1 12.5 8 12.5 1.5 8 1.5 8Z" /><circle cx="8" cy="8" r="2" /></Svg>
);
export const IEyeOff = () => (
  <Svg size={15}><path d="M2 2l12 12M6.6 3.7A6.7 6.7 0 0 1 8 3.5c4.1 0 6.5 4.5 6.5 4.5a11 11 0 0 1-1.9 2.4M4.3 4.9A11 11 0 0 0 1.5 8S3.9 12.5 8 12.5a6.4 6.4 0 0 0 3-.8" /></Svg>
);
export const ICal = () => (
  <Svg size={15}><rect x="2.5" y="3" width="11" height="10.5" rx="1.5" /><path d="M2.5 6.5h11M5.5 1.8v2.4M10.5 1.8v2.4" /></Svg>
);
export const ISearch = () => (
  <Svg><circle cx="7" cy="7" r="4.5" /><path d="m10.5 10.5 3 3" /></Svg>
);
