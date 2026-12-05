import { useContext, useEffect, useRef, useState } from "preact/hooks";
import type { WalletStateView } from "../bridge/api";
import { chainName, short } from "../lib/format";
import { gasPreference, gasSpeeds } from "../lib/gasSpeed";
import { useStore } from "../lib/store";
import { draftInNewChat, store } from "../state/app";
import { Button } from "./Button";
import { ChainHeadContext, useChainHead } from "./chainHead";
import { Popover } from "./Popover";

const GAS_COLORS = ["var(--pos)", "var(--warn)", "var(--neg)"];

// Converts a wei amount to gwei, or null when there is none.
function toGwei(wei: string | null): number | null {
  return wei && /^\d+$/.test(wei) ? Number(BigInt(wei)) / 1e9 : null;
}

// The reference's gasLevel: under 18 gwei is low, under 28 normal, else high.
function gasLevel(gwei: number): number {
  return gwei < 18 ? 0 : gwei < 28 ? 1 : 2;
}

function networkName(wallet: WalletStateView | null): string {
  return wallet?.connected && wallet.reportedChainId !== undefined ? chainName(wallet.reportedChainId, wallet.reportedChainName) : "—";
}

// The gas popover selects the initial priority preset for new payment reviews.
function GasBody({ net, onFee }: { net: string; onFee: (wei: string | null) => void }) {
  const { baseFeeWei } = useChainHead({ gas: true });
  const speed = useStore(gasPreference, (s) => s.speed);
  useEffect(() => onFee(baseFeeWei), [baseFeeWei]);
  return (
    <div style={{ width: "300px", padding: "8px" }}>
      <div class="ph" style={{ padding: "4px 4px 10px" }}>Gas on {net} · updates every few seconds</div>
      <p class="field-help">Base fee {toGwei(baseFeeWei)?.toFixed(1) ?? "—"} gwei. Set the starting priority for new payments.</p>
      <div class="gasg">
        {gasSpeeds.map((s) => (
          <button type="button" key={s.id} data-speed={s.id} aria-pressed={speed === s.id} onClick={() => gasPreference.set({ speed: s.id })}>
            <b>{s.label}</b>
            <small>{s.hint}</small>
          </button>
        ))}
      </div>
      <Button sm style={{ width: "100%", marginTop: "10px" }} onClick={() => void draftInNewChat("Is gas cheap right now?")}>
        Ask the agent
      </Button>
    </div>
  );
}

// The reference's #mcData: network, address, gas and block values kept off screen for the wallet card to read.
export function ChainChips() {
  const { blockNumber } = useContext(ChainHeadContext);
  const wallet = useStore(store, (s) => s.wallet);
  const [gasOpen, setGasOpen] = useState(false);
  const [gasWei, setGasWei] = useState<string | null>(null);
  const gasChip = useRef<HTMLSpanElement>(null);
  const blk = useRef<HTMLElement>(null);
  const gwei = toGwei(gasWei);
  const net = networkName(wallet);
  const watch = wallet?.connected && wallet.source === "watch_only";
  const off = !wallet?.connected || !wallet.address;

  useEffect(() => {
    const b = blk.current;
    if (!b || blockNumber === null) return;
    b.classList.remove("tick");
    void b.offsetWidth;
    b.classList.add("tick");
  }, [blockNumber]);

  return (
    <div class="mc-data" id="mcData" aria-hidden="true">
      <span id="blkChip"><span id="blkNet">{net}</span></span>
      <span id="wChip" class={`${off ? "off" : ""}${watch ? " watch" : ""}`.trim()}>
        <b id="wAddr">{off ? "Connect wallet" : short(wallet?.address ?? "")}</b>
      </span>
      <span id="gasChip" ref={gasChip} aria-expanded={gasOpen} onClick={() => setGasOpen(!gasOpen)}>
        <b id="gasV" style={gwei === null ? undefined : { color: GAS_COLORS[gasLevel(gwei)] }}>{gwei === null ? "—" : gwei.toFixed(1)}</b>
      </span>
      <span><b id="blkV" ref={blk}>{blockNumber === null ? "—" : `#${blockNumber.toLocaleString("en-US")}`}</b></span>
      <Popover anchor={gasChip.current} open={gasOpen} onClose={() => setGasOpen(false)} align="right">
        {gasOpen && <GasBody net={net} onFee={setGasWei} />}
      </Popover>
    </div>
  );
}
