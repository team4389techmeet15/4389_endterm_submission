import type { ComponentChildren } from "preact";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type WalletOperationInfo, type WalletResultNotice } from "../bridge/api";
import { useNow } from "../lib/hooks";
import { startOnboardingBackground } from "../lib/onboardingBackground";
import { useStore } from "../lib/store";
import { enterApp, skipWalletConnection, store, walletConnected } from "../state/app";
import { useWalletBrowsers } from "../views/SettingsParts";
import { SetupSteps } from "../views/SetupView";
import { cancelOperation, outcomeTitle, useOperationEnded, useOperationRefresh, useWalletAction } from "../views/WalletView";
import { IWallet, Logo, SvgDefs } from "./icons";
import { Popover } from "./Popover";
import { useMobileLayout } from "./useMobileLayout";

// The reference's enterApp timings: the check shows 520 ms, the card leaves over the app for 380 ms, then #auth
// fades out (.auth transition .6s).
const DONE_MS = 520;
const LEAVE_MS = 380;
const GONE_MS = 600;
const ENDED_TEXT = "The wallet request ended without a result";
// The reference's .fld.err .emsg height: one line of the message.
const ONE_LINE_PX = 20;
// Keeps the shared animated background behind desktop connection and setup steps.
function AuthBg() {
  const mobile = useMobileLayout();
  const lines = useRef<SVGSVGElement>(null);
  const glow = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    if (mobile || !lines.current || !glow.current) return undefined;
    return startOnboardingBackground(lines.current, glow.current);
  }, [mobile]);
  return <>
    <svg class="auth-bg" id="authBg" ref={lines} preserveAspectRatio="xMidYMid slice" aria-hidden="true" />
    <canvas class="auth-glow" id="authGlow" ref={glow} aria-hidden="true" />
  </>;
}

// Draws the reference's halftone dot fans beside the logo for one frame time t.
function drawDots(canvases: HTMLCanvasElement[], t: number): void {
  const light = document.documentElement.dataset.theme === "light";
  canvases.forEach((c, i) => {
    const dir = i === 0 ? -1 : 1;
    const x = c.getContext("2d");
    if (!x) return;
    const Wd = c.width;
    const Ht = c.height;
    x.clearRect(0, 0, Wd, Ht);
    for (let gy = 6; gy < Ht; gy += 12) {
      for (let gx = 6; gx < Wd; gx += 12) {
        const dx = dir < 0 ? Wd - gx : gx;
        const dy = Math.abs(gy - Ht / 2);
        const f = 1 - Math.hypot(dx * 0.9, dy * 2.1) / (Wd * 0.95);
        if (f <= 0) continue;
        const a = f * f * (0.55 + 0.45 * Math.sin(t / 420 + gx * 0.13 + gy * 0.21 + dir));
        if (a < 0.04) continue;
        x.fillStyle = light
          ? `rgba(22,104,255,${(a * 0.8).toFixed(3)})`
          : `rgba(${Math.round(110 + 80 * f)},${Math.round(150 + 60 * f)},255,${a.toFixed(3)})`;
        x.beginPath();
        x.arc(gx, gy, 1.6 + f * 0.9, 0, 6.283);
        x.fill();
      }
    }
  });
}

// The logo between its two animated dot fans.
function AuthLogo() {
  const left = useRef<HTMLCanvasElement>(null);
  const right = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    let raf = 0;
    const frame = (t: number) => {
      if (left.current && right.current) drawDots([left.current, right.current], t);
      raf = window.requestAnimationFrame(frame);
    };
    raf = window.requestAnimationFrame(frame);
    return () => window.cancelAnimationFrame(raf);
  }, []);
  return (
    <div class="alogo">
      <canvas id="dotsL" width={220} height={112} ref={left} />
      <Logo />
      <canvas id="dotsR" width={220} height={112} ref={right} />
    </div>
  );
}

// The reference's sign-in frame (#auth, #acard) around a step; shake restarts the card's shake each time it grows.
export function AuthFrame({ label, shake = 0, phase = "", steps = false, children }: {
  label: string;
  shake?: number;
  phase?: "" | "leaving" | "gone";
  steps?: boolean;
  children: ComponentChildren;
}) {
  const card = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const c = card.current;
    if (!c || shake === 0) return;
    c.classList.remove("shake");
    void c.offsetWidth;
    c.classList.add("shake");
  }, [shake]);
  return (
    <section
      class={`auth${steps ? " auth-steps" : " auth-connect"}${phase === "gone" ? " leaving gone" : phase ? " leaving" : ""}`}
      id="auth"
      aria-label={label}
    >
      <SvgDefs />
      <AuthBg />
      <div class={`acard${steps ? " setup-card" : ""}`} id="acard" ref={card}>
        {!steps && <AuthLogo />}
        {children}
      </div>
    </section>
  );
}

// The browser the bridge page opens in, chosen from a popover in the reference's menu style.
function BrowserChoice() {
  const { selected, options, saving, choose } = useWalletBrowsers();
  const [open, setOpen] = useState(false);
  const btn = useRef<HTMLButtonElement>(null);
  const current = options?.find((o) => o.id === selected);
  return (
    <>
      <button type="button" class="alink" ref={btn} aria-haspopup="menu" aria-expanded={open} onClick={() => setOpen(!open)}>
        Browser: {current ? current.name : "Automatic"}
      </button>
      <Popover anchor={btn.current} open={open} onClose={() => setOpen(false)} cls="auth-pop">
        <div class="ph">Open the wallet page in</div>
        {(options ?? []).map((o) => (
          <button
            type="button"
            key={o.id || "auto"}
            class={`pi${o.id === selected ? " on" : ""}`}
            role="menuitemradio"
            aria-checked={o.id === selected}
            disabled={!!saving}
            onClick={() => {
              setOpen(false);
              void choose(o.id);
            }}
          >
            <span>{o.name}{o.meta && <small>{o.meta}</small>}</span>
            <svg class="i ck" viewBox="0 0 16 16" aria-hidden="true"><path d="m3.5 8.5 3 3 6-7" /></svg>
          </button>
        ))}
      </Popover>
    </>
  );
}

// The failure text of a connect request: a refused call, the browser page's answer, or a request that ended without one.
function failureText(error: { title: string } | null, outcome: WalletResultNotice | null, ended: WalletOperationInfo | null): string {
  if (error) return error.title;
  if (outcome && outcome.kind === "connect" && outcome.status !== "ok") return outcomeTitle(outcome);
  return ended?.kind === "connect" ? ENDED_TEXT : "";
}

// Shakes the card when a failure appears or changes after mount, never for one that was already there.
function useShakeOnFailure(failure: string, shake: () => void): void {
  const last = useRef(failure);
  useEffect(() => {
    if (failure && failure !== last.current) shake();
    last.current = failure;
  }, [failure]);
}

// Sizes the error line to its text when it wraps, so a long message is never clipped; a one-line message keeps the
// reference's height transition.
function useWrappedError(failure: string) {
  const line = useRef<HTMLDivElement>(null);
  const [wraps, setWraps] = useState(false);
  useLayoutEffect(() => {
    const el = line.current;
    // scrollHeight is the text's full height even while the line is clipped to 0 or 20 px.
    if (el) setWraps(el.scrollHeight > ONE_LINE_PX);
  }, [failure]);
  return { line, wraps };
}

// Plays the reference's exit once ready: the check, then the app opens under the leaving card, then #auth fades and
// unmounts. A first run swaps to the setup steps in the same card instead. The gate cancels a leave by clearing authLeaving.
function useEnterApp(ready: boolean): "" | "leaving" | "gone" {
  const leaving = useStore(store, (s) => s.authLeaving);
  const [gone, setGone] = useState(false);
  useEffect(() => {
    if (!ready || leaving) return;
    const t = window.setTimeout(() => {
      if (enterApp().view !== "setup") store.set({ authLeaving: true });
    }, DONE_MS);
    return () => window.clearTimeout(t);
  }, [ready]);
  useEffect(() => {
    setGone(false);
    if (!leaving) return;
    const fade = window.setTimeout(() => setGone(true), LEAVE_MS);
    const end = window.setTimeout(() => store.set({ authLeaving: false }), LEAVE_MS + GONE_MS);
    return () => {
      window.clearTimeout(fade);
      window.clearTimeout(end);
    };
  }, [leaving]);
  return leaving ? (gone ? "gone" : "leaving") : "";
}

// The gate's one #auth frame: the connect card, then the first-run steps in the same card, so the frame never mounts twice.
export function AuthGate() {
  const setup = useStore(store, (s) => s.route.view === "setup");
  const connected = useStore(store, (s) => walletConnected(s.wallet));
  const phase = useEnterApp(connected && !setup);
  const [shake, setShake] = useState(0);
  const shakeNow = () => setShake((n) => n + 1);
  return (
    <AuthFrame label={setup ? "Set up" : "Connect wallet"} shake={shake} phase={phase} steps={setup}>
      {setup ? <SetupSteps /> : <ConnectCard onShake={shakeNow} />}
    </AuthFrame>
  );
}

// The "Connect wallet" card's content (spec 5.9): it starts the DA-14 bridge flow; onShake shakes the frame on a failure.
function ConnectCard({ onShake }: { onShake: () => void }) {
  const wallet = useStore(store, (s) => s.wallet);
  const outcome = useStore(store, (s) => s.walletOutcome);
  const [busy, error, run] = useWalletAction();
  const [browserTor, setBrowserTor] = useState(false);
  const [torBusy, setTorBusy] = useState(false);
  const op = wallet?.activeOperation;
  const now = useNow(!!op);
  useOperationRefresh(op, now);
  const [ended, clearEnded] = useOperationEnded(wallet, outcome);
  const connected = walletConnected(wallet);
  const available = wallet?.bridgeAvailable ?? true;
  const failure = available
    ? failureText(error, outcome, ended)
    : (wallet?.bridgeUnavailableNote ?? "The local wallet connection could not start.");
  useShakeOnFailure(failure, onShake);
  const { line, wraps } = useWrappedError(failure);

  useEffect(() => {
    void desktopAPI.getWalletBrowserTor().then(
      (res) => setBrowserTor(res.enabled),
      () => setBrowserTor(false)
    );
  }, []);

  function disableBrowserTor(): void {
    if (torBusy) return;
    setTorBusy(true);
    void desktopAPI.setWalletBrowserTor({ enabled: false }).then(
      (res) => {
        setBrowserTor(res.enabled);
        clearEnded();
      },
      () => undefined
    ).finally(() => setTorBusy(false));
  }

  function submit(e: Event): void {
    e.preventDefault();
    if (busy || op || connected) return;
    if (!available) {
      onShake();
      return;
    }
    clearEnded();
    void run(() => desktopAPI.connectWallet());
  }

  const state = connected ? " done" : busy || op ? " busy" : "";
  return (
    <>
      <h1 id="aTitle">Connect your wallet</h1>
      <p class="sub" id="aSub">Verity never holds your keys. Your browser wallet approves the connection and every payment.</p>
      <form class="aform" id="aform" novalidate onSubmit={submit}>
        {failure && <div class="fld err"><div class={`emsg${wraps ? " wrap" : ""}`} role="alert" ref={line}>{failure}</div></div>}
        <button class={`abtn${available ? " ready" : ""}${state}`} id="aBtn" type="submit" aria-disabled={!available} aria-busy={!!state.trim()}>
          <span class="tx" id="aBtnTx"><IWallet />Connect wallet</span>
          <span class="spin sp" />
          <svg class="i ck" viewBox="0 0 16 16" style={{ width: "18px", height: "18px", strokeWidth: 2.2 }} aria-hidden="true"><path d="m3.5 8.5 3 3 6-7" /></svg>
        </button>
      </form>
      {!op && <p class="cn-how">Opens a page in your default browser that talks to your wallet extension. Nothing is shared until you approve.</p>}
      {op ? (
        <>
          <p class="sub" aria-live="polite">
            Check that the page in your browser shows <b class="mono">{op.matchingCode}</b> before you approve anything in the wallet. If the codes differ, cancel.
          </p>
          <button type="button" class="alink" onClick={() => void cancelOperation(op)}>Cancel request</button>
        </>
      ) : (
        <>
          <details class="cn-browser-options"><summary>Browser options</summary><BrowserChoice /></details>
          {browserTor && (
            <button type="button" class="alink" disabled={torBusy} onClick={disableBrowserTor}>
              Opening through Tor — use normal browser instead
            </button>
          )}
        </>
      )}
      <div class="afoot cn-skip"><span>No wallet handy? You can still set up the assistant and chat.</span><button type="button" disabled={busy || !!op} onClick={skipWalletConnection}>Skip for now <span aria-hidden="true">→</span></button></div>
    </>
  );
}
