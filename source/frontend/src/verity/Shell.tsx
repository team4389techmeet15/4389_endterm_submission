import type { ComponentChildren } from "preact";
import { useEffect, useState } from "preact/hooks";
import { useStore } from "../lib/store";
import { isEmptyChat, store } from "../state/app";
import { ChainChips } from "./Chips";
import { CommandPalette } from "./CommandPalette";
import { SvgDefs } from "./icons";
import { SideNav } from "./SideNav";
import { Toasts } from "./Toasts";
import { TopBar } from "./TopBar";
import { ViewSlot } from "./ViewSlot";
import { paymentPane, TransactionPane } from "./TransactionPane";
import { ChainHeadContext, useChainHead } from "./chainHead";
import { useMobileLayout } from "./useMobileLayout";

// The reference's app frame (showApp, go): sidebar, top bar and the open view, which enters with the .view.on motion.
// strips are the app-wide status lines shown above the view.
export function Shell({ strips }: { strips?: ComponentChildren }) {
  const head = useChainHead({ gas: false });
  const route = useStore(store, (s) => s.route);
  const [sideOpen, setSideOpen] = useState(false);
  const mobile = useMobileLayout();
  const agentEmpty = useStore(store, (s) => route.view === "agent" && isEmptyChat(s, route.conversationId));
  const conversation = useStore(store, (s) => route.view === "agent" ? s.conversations.find((c) => c.id === route.conversationId) : undefined);
  const paneOpen = useStore(paymentPane, (s) => !!conversation && !conversation.readOnly && s.conversationId === conversation.id && s.open);

  useEffect(() => setSideOpen(false), [route]);
  useEffect(() => {
    if (!sideOpen || !mobile) return;
    const side = document.getElementById("side");
    side?.querySelector<HTMLButtonElement>(".mobile-new-chat")?.focus({ preventScroll: true });
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || document.querySelector(".pop.open")) return;
      if (e.key === "Escape") {
        e.preventDefault();
        setSideOpen(false);
        document.getElementById("hamb")?.focus();
      }
      if (e.key !== "Tab") return;
      const buttons = [...(side?.querySelectorAll<HTMLElement>('button:not(:disabled),[href],[tabindex="0"]') ?? [])].filter((el) => el.getClientRects().length > 0);
      const first = buttons[0], last = buttons.at(-1);
      if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last?.focus(); }
      if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first?.focus(); }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [sideOpen, mobile]);

  return (
    <ChainHeadContext.Provider value={head}>
      <SvgDefs />
      <ChainChips />
      <div class={`app in${sideOpen ? " sideopen" : ""}${paneOpen ? " xp-open" : ""}`}>
        <SideNav open={sideOpen} onClose={() => setSideOpen(false)} />
        <button type="button" class="mobile-menu-scrim" tabIndex={sideOpen ? 0 : -1} aria-label="Close menu" onClick={() => setSideOpen(false)} />
        <main
          class="main"
          id="main"
          onClick={(e) => sideOpen && !(e.target as Element).closest("#hamb") && setSideOpen(false)}
        >
          <TopBar route={route} onMenu={() => setSideOpen(!sideOpen)} menuOpen={sideOpen} />
          <section
            key={route.view}
            class={`view on${route.view === "agent" ? " agent" : ""}${agentEmpty ? " empty" : ""}`}
            id={`v-${route.view}`}
          >
            {strips}
            <ViewSlot route={route} />
          </section>
        </main>
        {conversation && !conversation.readOnly && <TransactionPane key={conversation.id} conversationId={conversation.id} />}
      </div>
      <CommandPalette />
      <Toasts />
    </ChainHeadContext.Provider>
  );
}
