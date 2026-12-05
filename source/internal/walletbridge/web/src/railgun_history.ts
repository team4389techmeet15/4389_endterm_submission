import type { TransactionHistoryItem } from "@railgun-community/shared-models";

// historyWire turns the engine's history into the shape Go checks (DA-80). Memo text is
// left out: the sender writes it, and nothing here needs it. NFTs are out of scope.
type HistoryItem = TransactionHistoryItem;

const historyCategory: Record<string, string> = {
  ShieldERC20s: "shield",
  UnshieldERC20s: "unshield",
  TransferSendERC20s: "transfer_send",
  TransferReceiveERC20s: "transfer_receive",
};

export function historyWire(items: HistoryItem[]): unknown[] {
  return items.slice(0, 500).map((it) => {
    const amounts: unknown[] = [];
    const add = (kind: string, a: { tokenAddress: string; amount: bigint; hasValidPOIForActiveLists?: boolean }, counterparty?: string) =>
      amounts.push({
        kind,
        token: a.tokenAddress,
        amountHex: "0x" + a.amount.toString(16),
        counterparty: counterparty ?? "",
        poiValid: a.hasValidPOIForActiveLists === true,
      });
    for (const a of it.receiveERC20Amounts) add("receive", a, a.senderAddress ?? undefined);
    for (const a of it.transferERC20Amounts) add("send", a, a.recipientAddress ?? undefined);
    for (const a of it.unshieldERC20Amounts) add("unshield", a, a.recipientAddress ?? undefined);
    for (const a of it.changeERC20Amounts) add("change", a);
    if (it.broadcasterFeeERC20Amount) add("fee", it.broadcasterFeeERC20Amount);
    return {
      txid: it.txid,
      ...(typeof it.blockNumber === "number" ? { blockNumber: it.blockNumber } : {}),
      ...(typeof it.timestamp === "number" ? { timestamp: Math.floor(it.timestamp) } : {}),
      category: historyCategory[it.category] ?? "unknown",
      amounts: amounts.slice(0, 32),
    };
  });
}
