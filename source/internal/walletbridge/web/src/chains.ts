// The chain table of internal/core/chain.go, as the wallet page names it. The page never
// calls wallet_addEthereumChain (DA-14) and never names an RPC URL of its own (DA-13).
export const CHAIN_NAMES: Readonly<Record<number, string>> = {
  11155111: "Ethereum Sepolia",
  31337: "Local test network",
  84532: "Base Sepolia",
  11155420: "OP Sepolia",
  421614: "Arbitrum Sepolia",
};

export function chainNameOf(chainId: number): string {
  return CHAIN_NAMES[chainId] ?? `Chain ${chainId}`;
}

// addChainSteps is the text that tells the user how to add chainId to the wallet by hand.
// rpcUrl is the local test network's loopback address, or "" for the user's own RPC.
export function addChainSteps(chainId: number, rpcUrl: string): string {
  const name = chainNameOf(chainId);
  return (
    `Add ${name} manually in your wallet extension:\n` +
    `- Network Name: ${name}\n` +
    `- Chain ID: ${chainId} (0x${chainId.toString(16)})\n` +
    `- RPC URL: ${rpcUrl || "enter your own RPC URL"}\n` +
    `- Currency Symbol: ETH\n\n` +
    `After adding the network in your wallet, return to Access Layer and retry.`
  );
}

export type ChainCheck =
  | { ok: true; chainIdHex: string }
  | { ok: false; errorCode: string; statusText: string; detailText: string; errorMessage?: string };

type Request = (method: string, params?: unknown[]) => Promise<unknown>;

function parseChain(raw: unknown): number | null {
  if (typeof raw !== "string" || !/^0x(?:0|[1-9a-f][0-9a-f]{0,12})$/i.test(raw)) {
    return null;
  }
  return Number.parseInt(raw.slice(2), 16);
}

// ensureWalletChain runs before every signature. When the wallet reports another chain, it
// asks the wallet to switch to chainId and reads the chain again. An answer of 4902
// (unknown chain) returns the steps to add the chain by hand.
export async function ensureWalletChain(
  request: Request,
  chainId: number,
  errorCode: (err: unknown) => number | null,
  // message is the wallet's own error text, kept with the result like a signing failure's.
  message: (err: unknown) => string = () => ""
): Promise<ChainCheck> {
  const first = await request("eth_chainId");
  if (parseChain(first) === chainId) {
    return { ok: true, chainIdHex: first as string };
  }
  const name = chainNameOf(chainId);
  try {
    await request("wallet_switchEthereumChain", [{ chainId: "0x" + chainId.toString(16) }]);
  } catch (err) {
    const errorMessage = message(err) || undefined;
    if (errorCode(err) === 4902) {
      return {
        ok: false,
        errorCode: "4902",
        statusText: `${name} is not in your wallet.`,
        detailText: addChainSteps(chainId, ""),
        errorMessage,
      };
    }
    return {
      ok: false,
      errorCode: errorCode(err) === 4001 ? "4001" : "chain_mismatch",
      statusText: `The wallet did not switch to ${name}.`,
      detailText: `Switch your wallet to ${name} (chain ID ${chainId}) and retry from Access Layer.`,
      errorMessage,
    };
  }
  const after = await request("eth_chainId");
  if (parseChain(after) !== chainId) {
    return {
      ok: false,
      errorCode: "chain_mismatch",
      statusText: "Wallet network does not match the approved chain.",
      detailText: `Wallet is on ${typeof after === "string" ? after : "unknown"} instead of chain ID ${chainId}. Switch networks and retry.`,
    };
  }
  return { ok: true, chainIdHex: after as string };
}
