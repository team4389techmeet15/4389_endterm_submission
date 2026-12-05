// Railgun balance sync with a deadline, kept free of engine imports so it can be unit tested.
//
// A sync that reaches its deadline stops waiting, but the engine's scan cannot be cancelled
// and keeps going. The next sync waits for that same scan instead of starting a second one
// beside it, so a slow first sync keeps its progress rather than piling up competing scans
// on the same RPC (which left the background engine "syncing" forever).

const inflightScans = new Map<string, Promise<boolean>>();

// scanOnce starts refresh for walletId unless a scan for it is already running, and returns
// that scan. It resolves true when the scan finishes and false when it fails.
export function scanOnce(walletId: string, refresh: () => Promise<unknown>): Promise<boolean> {
  let scan = inflightScans.get(walletId);
  if (!scan) {
    let started: Promise<unknown>;
    try {
      started = refresh();
    } catch (err) {
      started = Promise.reject(err);
    }
    scan = started
      .then(
        () => true,
        () => false,
      )
      .finally(() => {
        inflightScans.delete(walletId);
      });
    inflightScans.set(walletId, scan);
  }
  return scan;
}

// scanRunning says whether a scan for walletId is still in progress.
export function scanRunning(walletId: string): boolean {
  return inflightScans.has(walletId);
}

// syncWithDeadline waits for the wallet's scan until 15 s before deadlineMs. It returns true
// when the scan finished, false when it failed or the deadline came first. onTick runs once
// a second while it waits.
export async function syncWithDeadline(
  walletId: string,
  deadlineMs: number,
  onTick: () => void,
  refresh: () => Promise<unknown>,
): Promise<boolean> {
  const remaining = deadlineMs - Date.now() - 15000;
  if (remaining <= 0) return false;
  const ticker = globalThis.setInterval(onTick, 1000);
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      scanOnce(walletId, refresh),
      new Promise<boolean>((resolve) => {
        timer = globalThis.setTimeout(() => resolve(false), remaining);
      }),
    ]);
  } finally {
    globalThis.clearInterval(ticker);
    if (timer !== undefined) globalThis.clearTimeout(timer);
  }
}
