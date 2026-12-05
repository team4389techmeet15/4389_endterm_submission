import type { RailgunWalletView } from "../../bridge/api";

export interface WalletRows {
  /** The newest shield or private transfer is news for this reply. */
  op: boolean;
  /** The sync is news: the first scan has not finished, or a sync runs in the browser page. */
  sync: boolean;
}

// rowsNow says which rows of the private wallet card are news for a reply whose question was
// sent at sinceMs: an operation started in that turn or still moving, and a sync that is not
// done. A routine background sync of a synced wallet is not news, and neither is an old
// operation the reply's text already explains. The card keeps a row once shown, so the user
// sees it through to its end.
export function rowsNow(view: RailgunWalletView, sinceMs: number, browserSync: boolean): WalletRows {
  if (!view.supported || !view.enabled || !view.exists) return { op: false, sync: false };
  const op = view.operation;
  return {
    op: !!op && (!op.endedAtMs || op.startedAtMs >= sinceMs),
    sync: !view.scanComplete || browserSync,
  };
}
