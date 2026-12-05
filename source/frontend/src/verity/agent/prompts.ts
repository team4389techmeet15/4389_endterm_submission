import { desktopAPI, type ChatHints } from "../../bridge/api";

export interface PromptItem {
  label: string;
  text: string;
}

export interface PromptMenu {
  label: string;
  prompts: PromptItem[];
}

const gmxPrompts: PromptItem[] = [
  { label: "Help", text: "GMX help" },
  { label: "Balance", text: "balance on Arbitrum" },
  { label: "Positions", text: "GMX positions" },
  { label: "Liquidation risk", text: "GMX liquidation risk" },
  { label: "Orders", text: "GMX orders" },
  { label: "Bridge history", text: "bridge history" },
  { label: "Fund wallet", text: "bridge 0.01 ETH to Arbitrum Sepolia" },
  { label: "Open long", text: "long ETH 2x with 0.005 ETH on GMX" },
  { label: "Open short", text: "short ETH 2x with 0.005 ETH on GMX" },
  { label: "Close position", text: "close my GMX ETH long" },
  { label: "Close half", text: "close half my GMX ETH long" },
  { label: "Stop-loss", text: "set a GMX stop-loss at 1800 on my ETH long" },
  { label: "Take-profit", text: "take profit at 2200 on my ETH long" },
  { label: "Cancel order", text: "cancel my GMX order" },
];

const liquidityPrompts: PromptItem[] = [
  { label: "Help", text: "liquidity help" },
  { label: "Pool reserves", text: "show reserves for the 0.3% pool" },
  { label: "Swap quote", text: "quote selling 0.001 ETH on the 0.05% pool" },
  { label: "My positions", text: "liquidity positions" },
  { label: "History", text: "liquidity history" },
  { label: "New position", text: "add liquidity [WETH amount] ETH and [USDC amount] USDC to the 0.3% pool between [lower price] and [upper price]" },
  { label: "Add to position", text: "add [WETH amount] ETH and [USDC amount] USDC to position [ID]" },
  { label: "Remove liquidity", text: "remove [percentage]% of position [ID]" },
  { label: "Collect fees", text: "collect fees from position [ID]" },
  { label: "Close empty position", text: "close position [ID]" },
];

// Puts what the app already knows into a menu command: the newest open
// alert, the user's own vault, an open expected payment, the default destination. Fields
// it cannot know (amounts, addresses, names) stay for the user.
let hintsCache: { at: number; hints: ChatHints } | null = null;
export async function fillTemplate(text: string): Promise<string> {
  if (!/\[(number|my vault|expected payment id|destination)\]/.test(text)) return text;
  try {
    if (!hintsCache || Date.now() - hintsCache.at > 10_000) {
      hintsCache = { at: Date.now(), hints: await desktopAPI.getChatHints() };
    }
  } catch {
    return text;
  }
  const h = hintsCache.hints;
  let out = text;
  if (h.openAlert) out = out.replace("[number]", h.openAlert);
  if (h.ownVaults[0]) out = out.replace("[my vault]", h.ownVaults[0]);
  if (h.openExpectations[0]) out = out.replace("[expected payment id]", h.openExpectations[0]);
  if (h.destination) out = out.replace("[destination]", h.destination);
  return out;
}

export const walletCommandMenus: PromptMenu[] = [
  { label: "Trading", prompts: [
    { label: "Help", text: "trading help" },
    { label: "Orders", text: "trading orders" },
    { label: "Positions and P&L", text: "trading positions" },
    { label: "Create limit order", text: "sell [amount] ETH for USDC when ETH is above [price]" },
    { label: "Create stop-loss", text: "sell [amount] ETH for USDC when ETH is below [price], no worse than [worst price]" },
    { label: "Create bracket", text: "sell [amount] ETH for USDC with a stop at [stop price], no worse than [worst price], and take profit at [target price]" },
    { label: "Schedule buys", text: "buy ETH with [amount] USDC every day for [number of days] days" },
    { label: "Approve order budget once", text: "approve the budget of my USDC order" },
    { label: "Fill ready order", text: "fill my order" },
    { label: "Transactions in a time range", text: "show my transactions from [start YYYY-MM-DD HH:MM] to [end YYYY-MM-DD HH:MM]" },
    { label: "Cancel limit order", text: "cancel my limit order" },
    { label: "Cancel stop-loss", text: "cancel my stop-loss order" },
    { label: "Cancel take-profit", text: "cancel my take-profit order" },
    { label: "Cancel scheduled order", text: "cancel my recurring order" },
    { label: "Cancel open orders", text: "cancel all my open orders" },
  ] },
  { label: "Lending", prompts: [
    { label: "Help", text: "lending help" },
    { label: "Positions", text: "lending positions" },
    { label: "Market and health factor", text: "Aave market" },
    { label: "History", text: "lending history" },
    { label: "Approve", text: "approve [amount] [Aave asset] for Aave" },
    { label: "Supply", text: "supply [amount] [Aave asset] to Aave" },
    { label: "Withdraw", text: "withdraw [amount] [Aave asset] from Aave" },
  ] },
  { label: "Staking", prompts: [
    { label: "Help", text: "staking help" },
    { label: "Balances", text: "staking balances" },
    { label: "History", text: "staking history" },
    { label: "Stake ETH", text: "stake [amount] ETH" },
    { label: "Approve stETH", text: "approve [amount] stETH for wrapping" },
    { label: "Wrap stETH", text: "wrap [amount] stETH" },
    { label: "Unwrap wstETH", text: "unwrap [amount] wstETH" },
  ] },
  { label: "GMX", prompts: gmxPrompts },
  { label: "Cross-chain", prompts: [
    { label: "Help", text: "cross-chain help" },
    { label: "Transfer history", text: "bridge history" },
    { label: "Destination balance", text: "balance on [destination]" },
    { label: "Bridge ETH", text: "bridge [amount] ETH to [destination]" },
    { label: "Transfer USDC", text: "send [amount] USDC to [destination]" },
  ] },
  { label: "Flash loans", prompts: [
    { label: "Help", text: "flash help" },
    { label: "Receiver status", text: "flash status" },
    { label: "Set up receiver", text: "set up flash loans" },
    { label: "Find opportunity", text: "find a flash arbitrage for [amount] [flash asset]" },
    { label: "Review arbitrage", text: "flash arbitrage [amount] [flash asset]" },
    { label: "History", text: "flash history" },
  ] },
  { label: "V3 liquidity", prompts: liquidityPrompts },
  { label: "Morpho", prompts: [
    { label: "Help", text: "Morpho help" },
    { label: "Vaults", text: "Morpho vaults" },
    { label: "Markets", text: "Morpho markets" },
    { label: "My positions and health", text: "my Morpho positions" },
    { label: "Deposit into a vault", text: "deposit 10 USDC into Morpho vault optimex-usdc" },
    { label: "Withdraw from a vault", text: "withdraw all from Morpho vault optimex-usdc" },
    { label: "Lend", text: "lend 10 USDC on Morpho weth-usdc" },
    { label: "Withdraw lent", text: "withdraw all my lent USDC from Morpho weth-usdc" },
    { label: "Add collateral", text: "add 0.01 WETH collateral on Morpho weth-usdc" },
    { label: "Borrow", text: "borrow 5 USDC on Morpho weth-usdc" },
    { label: "Repay", text: "repay all on Morpho weth-usdc" },
    { label: "Remove collateral", text: "remove all WETH collateral on Morpho weth-usdc" },
    { label: "Vault V2 deposit", text: "deposit 5 USDC into Morpho vault morpho-usdc-v2" },
    { label: "Create a market", text: "create Morpho market weth-usdc-77" },
    { label: "My vaults", text: "my Morpho vaults" },
    { label: "Set my vault's cap", text: "set my Morpho vault [my vault] cap on weth-usdc to [amount]" },
    { label: "Accept a pending cap", text: "accept cap on my Morpho vault [my vault] for weth-usdc" },
    { label: "Rename my vault", text: "rename my Morpho vault [my vault] to [new name]" },
    { label: "Liquidations", text: "Morpho liquidations" },
    { label: "History", text: "Morpho history" },
  ] },
  { label: "Contract watcher", prompts: [
    { label: "Help", text: "watcher help" },
    { label: "Open alerts", text: "show alerts" },
    { label: "My activity", text: "show my activity" },
    { label: "Watcher status", text: "watcher status" },
    { label: "Acknowledge alert", text: "acknowledge alert [number]" },
    { label: "Expect a payment", text: "I'll receive [amount] USDC from [sender address]" },
    { label: "Expected payments", text: "expected payments" },
    { label: "Stop waiting for a payment", text: "stop waiting for expected payment [expected payment id]" },
    { label: "GMX liquidation risk", text: "GMX liquidation risk" },
    { label: "Aave market", text: "Aave market" },
    { label: "Morpho positions", text: "my Morpho positions" },
  ] },
];

const PLACEHOLDER_FIELD = /\[(?:WETH amount|USDC amount|lower price|upper price|percentage|ID|amount|price|worst price|stop price|target price|number of days|Aave asset|destination|flash asset|number|my vault|new name|sender address|expected payment id|start YYYY-MM-DD HH:MM|end YYYY-MM-DD HH:MM)\]/;

// True while a command template still has a bracketed field to fill.
export function hasPlaceholder(text: string): boolean {
  return PLACEHOLDER_FIELD.test(text);
}
