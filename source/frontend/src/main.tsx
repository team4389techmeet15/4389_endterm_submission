import { render } from "preact";
import { App } from "./App";
import { bridgeMode, initBridge } from "./bridge/api";
import "./styles/tokens.css";
import "./styles/base.css";
import "./styles/components.css";
import "./styles/layout.css";
import "./styles/chat.css";
import "./styles/markdown.css";
import "./styles/pages.css";
import "./styles/verity.css";
import "./styles/scaffold.css";
import "./styles/mobile.css";

// The dev sink lock is opt-in: a page opened with ?sinklock=1 runs under it.
function sinkLockRequested(): boolean {
  return new URLSearchParams(window.location.search).get("sinklock") === "1";
}

async function start(): Promise<void> {
  await initBridge();
  if (import.meta.env.DEV && bridgeMode() === "mock" && sinkLockRequested()) {
    const lock = await import("./dev/sinkLock");
    lock.installDevSinkLock();
  }
  const root = document.getElementById("app");
  if (root) {
    render(<App />, root);
  }
  if (import.meta.env.DEV && bridgeMode() === "mock") {
    const panel = await import("./dev/devPanel");
    panel.mountDevPanel();
  }
}

void start();
