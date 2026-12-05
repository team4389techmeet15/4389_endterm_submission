import type { GrantView } from "../bridge/api";

// Computes display progress with integer arithmetic and rejects inconsistent usage snapshots.
export function grantUsageProgress(usage: GrantView["usage"]) {
  if (!usage) return null;
  const values = [usage.spent, usage.remaining, usage.limit];
  if (values.some((value) => !/^\d+(\.\d{1,18})?$/.test(value))) return null;
  const decimals = Math.max(...values.map((value) => value.split(".")[1]?.length ?? 0));
  const units = values.map((value) => {
    const [whole, fraction = ""] = value.split(".");
    return BigInt(whole! + fraction.padEnd(decimals, "0"));
  });
  const [spent, remaining, limit] = units as [bigint, bigint, bigint];
  if (limit <= 0n || spent + remaining !== limit) return null;
  const tenths = spent * 1000n / limit;
  const percent = Number(tenths) / 10;
  const label = spent > 0n && tenths === 0n ? "<0.1%" : `${percent}%`;
  return { ...usage, percent, label: `${label} used${usage.periodSeconds ? " this period" : ""}` };
}
