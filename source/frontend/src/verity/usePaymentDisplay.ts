import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type ActivityUSDQuote, type ContactView } from "../bridge/api";
import { contactUSD } from "./contactActivity";
import { shortAddress } from "../lib/format";

// Loads optional display metadata without changing the reviewed payment or its signing data.
export function usePaymentDisplay(chainId: number) {
  const [contacts, setContacts] = useState<ContactView[]>([]);
  const [quote, setQuote] = useState<ActivityUSDQuote | null>(null);
  useEffect(() => {
    let cancelled = false;
    setQuote(null);
    void desktopAPI.listContacts().then((r) => { if (!cancelled) setContacts(r.contacts); }).catch(() => {});
    void desktopAPI.listWatchActivity(1, true).then((r) => {
      if (!cancelled && r.usdQuote?.chainId === chainId) setQuote(r.usdQuote);
    }).catch(() => {});
    return () => { cancelled = true; };
  }, [chainId]);
  return {
    contacts,
    recipient(to: string, name?: string) {
      const contact = contacts.find((c) => c.address.toLowerCase() === to.toLowerCase());
      return { label: contact?.label || name || shortAddress(to), subtitle: [name || contact?.ens, shortAddress(to)].filter(Boolean).join(" · ") };
    },
    usd(amount: string, asset = "ETH") {
      return contactUSD({ id: "", amount, asset, chainId, ...(asset === "ETH" ? { priceAsset: "ETH" } : {}), incoming: false, state: "Confirmed", time: 0 }, quote);
    },
    quoteTitle: quote ? `Current oracle estimate · updated ${new Date(quote.updatedAtMs).toLocaleString()}. Not a historical USD valuation.` : "",
  };
}
