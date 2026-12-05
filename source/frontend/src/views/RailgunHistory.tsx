import { useState } from "preact/hooks";
import { desktopAPI, type RailgunHistoryItemView } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { Badge, Button } from "../ui/controls";

// Private history (DA-80, Proposed): the background engine decrypts the wallet's Railgun
// history with its viewing key, on this Mac, and Go checks it before it shows here.

const categoryLabel: Record<RailgunHistoryItemView["category"], string> = {
  shield: "Shielded",
  unshield: "Unshielded",
  transfer_send: "Sent privately",
  transfer_receive: "Received privately",
  unknown: "Other",
};

const kindLabel: Record<string, string> = {
  receive: "+",
  send: "−",
  unshield: "−",
  change: "change",
  fee: "fee",
};

export function shortAddr(a: string): string {
  return a.length > 18 ? `${a.slice(0, 10)}…${a.slice(-6)}` : a;
}

export const SEPOLIA_TX = "https://sepolia.etherscan.io/tx/";

export function RailgunHistory({ disabled }: { disabled: boolean }) {
  const [items, setItems] = useState<RailgunHistoryItemView[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function load(): Promise<void> {
    setBusy(true);
    setError(null);
    try {
      setItems((await desktopAPI.railgunHistory()).items);
    } catch (err) {
      setError(describeThrown(err).title);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div class="railgun-history">
      <div class="row-form-actions">
        <Button size="sm" variant="quiet" busy={busy} disabled={disabled || busy} onClick={() => void load()}>
          {items ? "Refresh private history" : "Show private history"}
        </Button>
      </div>
      {error && (
        <p class="field-help" role="alert">
          {error}
        </p>
      )}
      {items && items.length === 0 && <p class="field-help">No private transactions yet.</p>}
      {items && items.length > 0 && (
        <ul aria-label="Private history">
          {items.map((it) => (
            <li key={it.txid}>
              <p>
                <strong>{categoryLabel[it.category]}</strong>
                {it.timestampMs ? ` · ${new Date(it.timestampMs).toLocaleString()}` : ""}
                {it.blockNumber ? ` · block ${it.blockNumber}` : ""}
                {" · "}
                {/* The public transaction, opened in the system browser after the app asks. */}
                <button
                  type="button"
                  class="link-button"
                  title="Open the public side of this transaction on Sepolia Etherscan"
                  onClick={() => void desktopAPI.openExternalLink({ url: SEPOLIA_TX + it.txid }).catch(() => undefined)}
                >
                  {shortAddr(it.txid)}
                </button>
              </p>
              <ul>
                {it.amounts.map((a, i) => (
                  <li key={i} class="field-help">
                    {kindLabel[a.kind] ?? a.kind} {a.amount} {a.listed ? a.asset : `${a.asset} ${shortAddr(a.token)}`}
                    {a.counterparty ? ` · ${a.kind === "receive" ? "from" : "to"} ${shortAddr(a.counterparty)}` : ""}{" "}
                    {a.kind !== "change" && a.kind !== "fee" && (
                      <Badge tone={a.poiValid ? "success" : "warning"}>{a.poiValid ? "Proof of Innocence valid" : "No valid Proof of Innocence yet"}</Badge>
                    )}
                  </li>
                ))}
              </ul>
            </li>
          ))}
        </ul>
      )}
      <p class="field-help">
        Decrypted on this Mac with your viewing key. Etherscan links show only the public side of each transaction.
      </p>
    </div>
  );
}
