import { describeThrown } from "../lib/errors";

// A thrown bridge error as one sentence: its title, then its detail when there is one.
export function rpcErrorText(err: unknown): string {
  const copy = describeThrown(err, { kind: "rpc" });
  return copy.detail ? `${copy.title} ${copy.detail}` : copy.title;
}
