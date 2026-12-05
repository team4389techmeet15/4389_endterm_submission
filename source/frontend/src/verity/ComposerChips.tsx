import type { GrantView } from "../bridge/api";

// A grant counts as active when Go says so, or, without a status, until it expires.
export function isActive(g: GrantView): boolean {
  return g.status ? g.status === "active" : g.expiresAt * 1000 > Date.now();
}

// The reference's PERIODS names; another period is said in hours.
const PERIOD_NAMES: Record<number, string> = { 120: "2 minutes", 86_400: "day", 604_800: "week", 2_592_000: "month" };

export function periodName(seconds: number): string {
  return PERIOD_NAMES[seconds] ?? `${Math.round(seconds / 3600)} hours`;
}
