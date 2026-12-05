import { useEffect, useState } from "preact/hooks";
import { createContext } from "preact";
import { desktopAPI } from "../bridge/api";
import { errorCode } from "../lib/errors";
import { ANVIL } from "../lib/format";
import { useStore } from "../lib/store";
import { store } from "../state/app";

export interface ChainHead {
  blockNumber: number | null;
  baseFeeWei: string | null;
}

// The reference's block intervals: 4 s on Anvil, 12 s on any other chain.
const ANVIL_MS = 4000;
const CHAIN_MS = 12_000;
const EMPTY: ChainHead = { blockNumber: null, baseFeeWei: null };
export const ChainHeadContext = createContext<ChainHead>(EMPTY);
// A read that finds the chain gate taken retries once after this long (a controller choice, not a reference value).
const BUSY_RETRY_MS = 1000;

// Polls the chain head while the window is visible. Without gas, baseFeeWei stays null. A failed read, chain_busy
// included, keeps the last values.
export function useChainHead(opts: { gas: boolean }): ChainHead {
  const rpcId = useStore(store, (s) => s.settings?.activeRpcId ?? "");
  const [head, setHead] = useState({ rpcId, value: EMPTY });

  useEffect(() => {
    setHead({ rpcId, value: EMPTY });
    let alive = true;
    let timer = 0;
    let interval = CHAIN_MS;
    let retried = false;
    const visible = () => document.visibilityState === "visible";
    const schedule = (ms = interval) => {
      window.clearTimeout(timer);
      if (alive && visible()) timer = window.setTimeout(() => void read(), ms);
    };
    async function read(): Promise<void> {
      try {
        const h = await desktopAPI.getChainHead();
        if (!alive) return;
        interval = h.chainId === ANVIL ? ANVIL_MS : CHAIN_MS;
        setHead({ rpcId, value: { blockNumber: h.blockNumber, baseFeeWei: opts.gas ? h.baseFeeWei : null } });
        retried = false;
      } catch (err) {
        // The chips keep their last values until a read succeeds; a busy chain gate gets one quick retry.
        if (errorCode(err) === "chain_busy" && !retried) {
          retried = true;
          schedule(BUSY_RETRY_MS);
          return;
        }
      }
      schedule();
    }
    const onVisibility = () => (visible() ? void read() : window.clearTimeout(timer));
    if (visible()) void read();
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      alive = false;
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [opts.gas, rpcId]);

  return head.rpcId === rpcId ? head.value : EMPTY;
}
