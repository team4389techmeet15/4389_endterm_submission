import { useEffect, useState } from "preact/hooks";
import { desktopAPI, subscribeAppNotices, type ActivityUSDQuote, type GetMemoryResponse, type PaymentReceipt, type WatchActivityRow } from "../../bridge/api";
import { writeClipboard } from "../../lib/clipboard";
import { describeThrown } from "../../lib/errors";
import { ANVIL, chainName, short } from "../../lib/format";
import { useStore } from "../../lib/store";
import { store, toast } from "../../state/app";
import { InfoTip } from "../../ui/controls";
import { Button } from "../Button";
import { ContactTransaction } from "../ContactTransaction";
import { ReceiptDialog } from "../ReceiptDetails";
import { activityAmount, contactUSD, walletActivity, type ContactActivityRow } from "../contactActivity";
import { Dropdown } from "../Dropdown";
import { ICopy, IDownload, ISearch } from "../icons";
import { Panel } from "../Panel";
import { Table } from "../Table";
import { TokBadge } from "./TokBadge";

const PAGE = 25;
const TYPES = [
  { id: "all", label: "All types" },
  { id: "out", label: "Sent" },
  { id: "in", label: "Received" },
];

// The wallet's transfers on every watched network, plus the app's payments on the active one.
function useTransactions() {
  const wallet = useStore(store, (s) => s.wallet?.address);
  const chainId = useStore(store, (s) => s.settings?.rpcs.find((r) => r.isActive)?.chainId);
  const [activity, setActivity] = useState<WatchActivityRow[]>([]);
  const [memory, setMemory] = useState<GetMemoryResponse | null>(null);
  const [receipts, setReceipts] = useState<PaymentReceipt[]>([]);
  const [quote, setQuote] = useState<ActivityUSDQuote | null>(null);
  const [ready, setReady] = useState(false);
  const [revision, setRevision] = useState(0);
  useEffect(() => subscribeAppNotices((notice) => {
    if (["payment.receipt", "grant.payment", "watch.updated", "watch.activity", "wallet.updated"].includes(notice.kind)) setRevision((r) => r + 1);
  }), []);
  useEffect(() => {
    let live = true;
    const load = () => Promise.allSettled([
      desktopAPI.listWatchActivity(500, true).then((r) => { if (live) { setActivity(r.activity); setQuote(r.usdQuote ?? null); } }),
      desktopAPI.getMemory().then((r) => live && setMemory(r)),
      desktopAPI.listPayments().then((r) => live && setReceipts(r.receipts)),
    ]).finally(() => live && setReady(true));
    void load();
    const refresh = window.setInterval(() => void load(), 60_000);
    return () => { live = false; window.clearInterval(refresh); };
  }, [wallet, chainId, revision]);
  const fees = new Map(receipts.filter((x) => x.txHash && x.actualFeeWei).map((x) => [x.txHash.toLowerCase(), x.actualFeeWei]));
  const rows = walletActivity(activity, memory, { paymentChainId: chainId, paymentFees: fees });
  // A payment the app made opens its receipt; any other transaction is read from the chain.
  const receiptOf = (row: ContactActivityRow) => (row.hash ? receipts.find((x) => x.txHash.toLowerCase() === row.hash!.toLowerCase()) : undefined);
  return { rows, memory, quote, ready, receiptOf };
}

function dateTime(ms: number): string {
  if (!Number.isFinite(ms)) return "Unknown";
  const d = new Date(ms), p = (n: number) => String(n).padStart(2, "0");
  return `${p(d.getDate())}-${p(d.getMonth() + 1)}-${d.getFullYear()} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

function networkName(id?: number): string {
  return id === ANVIL ? "Local test network" : chainName(id);
}

function feeText(wei?: string): string {
  return wei ? activityAmount(wei, 18) ?? "" : "";
}

function csvCell(v: string): string {
  return /[",\n]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v;
}

// The Overview's transactions: totals, search and filters, a statement export, then the table.
export function Transactions() {
  const { rows, memory, quote, ready, receiptOf } = useTransactions();
  const [query, setQuery] = useState("");
  const [type, setType] = useState("all");
  const [network, setNetwork] = useState("all");
  const [shown, setShown] = useState(PAGE);
  const [selected, setSelected] = useState<ContactActivityRow | null>(null);
  const [exporting, setExporting] = useState(false);

  const contacts = new Map((memory?.contacts ?? []).map((c) => [c.address.toLowerCase(), c]));
  const party = (row: ContactActivityRow): string => {
    const c = row.counterparty ? contacts.get(row.counterparty.toLowerCase()) : undefined;
    return c?.ens || c?.label || row.label || (row.counterparty ? short(row.counterparty) : "—");
  };
  const networks = [{ id: "all", label: "All networks" }, ...[...new Set(rows.map((r) => r.chainId).filter((id): id is number => id !== undefined))].map((id) => ({ id: String(id), label: networkName(id) }))];
  const q = query.trim().toLowerCase();
  const visible = rows.filter((row) =>
    (type === "all" || (type === "in") === row.incoming) &&
    (network === "all" || String(row.chainId) === network) &&
    (!q || [party(row), row.counterparty, row.asset, row.hash, row.amount].some((v) => v?.toLowerCase().includes(q))));

  const fees = rows.reduce((sum, r) => sum + BigInt(r.feeWei && /^\d+$/.test(r.feeWei) ? r.feeWei : 0), 0n);
  const incoming = rows.filter((r) => r.incoming).length;
  const first = visible[visible.length - 1], last = visible[0];
  const range = first && last ? `${dateTime(first.time).slice(0, 10)} to ${dateTime(last.time).slice(0, 10)}` : "";

  async function copyCSV(): Promise<void> {
    const head = ["Date", "Type", "Asset", "Amount", "Counterparty", "Address", "Value (USD)", "Fee (ETH)", "Network", "Status", "Transaction"];
    const lines = visible.map((r) => [dateTime(r.time), r.incoming ? "Received" : "Sent", r.asset, `${r.incoming ? "" : "-"}${r.amount}`, party(r), r.counterparty ?? "", contactUSD(r, quote) ?? "", feeText(r.feeWei), networkName(r.chainId), r.state, r.hash ?? ""].map(csvCell).join(","));
    try {
      await writeClipboard([head.join(","), ...lines].join("\n"));
      toast(`${visible.length} transactions copied as CSV.`);
    } catch (err) {
      toast(describeThrown(err).title, "error");
    }
  }

  async function downloadPDF(): Promise<void> {
    const watchIds = visible.flatMap((r) => (r.watchId !== undefined ? [r.watchId] : []));
    const paymentTxs = visible.flatMap((r) => (r.paymentTx ? [r.paymentTx] : []));
    setExporting(true);
    try {
      const res = await desktopAPI.downloadStatement({ watchIds, paymentTxs });
      if (res.saved) toast(res.openedInPreview ? "Statement opened in Preview. Save it from there." : "Statement saved.");
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setExporting(false);
    }
  }

  const summary = `${rows.length} total · ${incoming} in · ${rows.length - incoming} out · ${activityAmount(fees.toString(), 18) ?? "0"} ETH fees`;
  return (
    <Panel id="txSec" title="Transactions" icon={<InfoTip label="transactions">Money in and out of your wallet. The app reads them from Ethereum Sepolia and Arbitrum Sepolia, and adds the payments it made on your active network. USD values use the current Chainlink price, not the price at the time.</InfoTip>} tools={<>
      <span class="mut" style={{ fontSize: "13.5px" }}>{summary}</span>
      <div class="tools">
        <div class="search">
          <input id="txQ" placeholder="Search by name, address, asset or hash" aria-label="Search transactions" value={query} onInput={(e) => { setQuery(e.currentTarget.value); setShown(PAGE); }} />
          <ISearch />
        </div>
        <Dropdown label="Type" options={TYPES} value={type} onPick={(v) => { setType(v); setShown(PAGE); }} />
        <Dropdown label="Network" options={networks} value={network} onPick={(v) => { setNetwork(v); setShown(PAGE); }} />
      </div>
    </>}>
      <div class="stmt sm">
        <span class="di"><IDownload /></span>
        <div class="t"><b>Statement</b><small>{visible.length} transaction{visible.length === 1 ? "" : "s"}{range ? ` · ${range}` : ""}</small></div>
        <Button sm disabled={!visible.length} onClick={() => void copyCSV()}><ICopy />Copy CSV</Button>
        <Button sm disabled={!visible.some((r) => r.watchId !== undefined || r.paymentTx)} busy={exporting} onClick={() => void downloadPDF()}><IDownload />Download PDF</Button>
      </div>
      <div class="cp-table">
        <Table columns={[{ label: "Asset" }, { label: "Type" }, { label: "Counterparty" }, { label: "Amount", cls: "r" }, { label: "Value", cls: "r" }, { label: "Fee", cls: "r" }, { label: "Date" }, { label: "Status" }]}>
          {visible.length === 0 ? (
            <tr class="empty-row"><td colSpan={8}>{!ready ? "Loading transactions…" : rows.length ? "No transactions match." : "No transactions yet."}</td></tr>
          ) : visible.slice(0, shown).map((row) => {
            const usd = contactUSD(row, quote);
            const open = () => row.hash && setSelected(row);
            return (
              <tr key={row.id} tabIndex={row.hash ? 0 : undefined} title={row.hash ? `Transaction ${row.hash}` : undefined} onClick={open} onKeyDown={(e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); open(); } }}>
                <td><span class="tok"><TokBadge sym={row.asset} size={20} />{row.asset}</span></td>
                <td><span class={`side-p ${row.incoming ? "in" : "out"}`}>{row.incoming ? "Received" : "Sent"}</span></td>
                <td title={row.counterparty}>{party(row)}</td>
                <td class={`r ${row.incoming ? "pos" : "neg"}`}>{row.incoming ? "+" : "−"}{row.amount} {row.asset}</td>
                <td class="r mut">{usd ?? "—"}</td>
                <td class="r mut">{feeText(row.feeWei) || "—"}</td>
                <td class="mut">{dateTime(row.time)}</td>
                <td><span class={`st${row.state === "Failed" ? " fail" : row.state === "Confirmed" ? "" : " pend"}`}><i />{row.state}</span></td>
              </tr>
            );
          })}
        </Table>
      </div>
      {visible.length > shown && <div class="morebar"><Button sm onClick={() => setShown(shown + PAGE)}>Show more</Button></div>}
      {selected && (() => {
        const receipt = receiptOf(selected);
        return receipt ? <ReceiptDialog receipt={receipt} onClose={() => setSelected(null)} /> : <ContactTransaction row={selected} onClose={() => setSelected(null)} />;
      })()}
    </Panel>
  );
}
