import { useEffect, useRef } from "preact/hooks";
import { desktopAPI, subscribeNotices } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { useStore } from "../lib/store";
import { startShortcutPayment, store, toast, walletConnected } from "../state/app";

// Receives pending payment links after wallet and model setup, on any app page.
export function IncomingPaymentLinks() {
  const ready = useStore(store, (s) => s.boot === "ready" && walletConnected(s.wallet) &&
    !!s.settings?.models.length && s.route.view !== "connect" && s.route.view !== "setup");
  const pending = useStore(store, (s) => s.shortcutReview);
  const taking = useRef(false);
  const queued = useRef(false);

  useEffect(() => {
    if (!pending) return;
    const timer = window.setTimeout(() => {
      if (store.get().shortcutReview?.link.id === pending.link.id) {
        store.set({ shortcutReview: null });
        toast("The card request expired. Review any draft manually or tap the card again.", "error");
      }
    }, Math.max(0, pending.link.expiresAtMs - Date.now()));
    return () => window.clearTimeout(timer);
  }, [pending?.link.id]);

  useEffect(() => {
    if (!ready) return;
    const take = async () => {
      if (taking.current) { queued.current = true; return; }
      taking.current = true;
      try {
        for (;;) {
          if (!walletConnected(store.get().wallet)) break;
          const result = await desktopAPI.takePaymentLink();
          if (!result.found) break;
          if (result.error) {
            toast(result.error.message, "error");
          } else if (result.link) {
            toast("Preparing card payment. Check the details before approving.");
            await startShortcutPayment(result.link);
          }
        }
      } catch (err) {
        toast(describeThrown(err).title, "error");
      } finally {
        taking.current = false;
        if (queued.current) { queued.current = false; void take(); }
      }
    };
    const unsubscribe = subscribeNotices((notice) => {
      if (notice.kind === "payment.link") void take();
      if (notice.kind === "payment.link_error") toast("A card request was refused or the queue is full. Check pending requests before tapping again.", "error");
    });
    void take();
    return unsubscribe;
  }, [ready]);

  return null;
}
