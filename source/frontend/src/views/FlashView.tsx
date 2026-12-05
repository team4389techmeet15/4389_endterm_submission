import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type FlashOpportunity, type FlashStatus } from "../bridge/api";
import { InfoTip, TextField } from "../ui/controls";
import { describeThrown } from "../lib/errors";
import { toast } from "../state/app";
import { Button } from "../verity/Button";
import { Panel } from "../verity/Panel";

export function FlashView() {
  const [status, setStatus] = useState<FlashStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [amount, setAmount] = useState("2000000000");
  const [opportunity, setOpportunity] = useState<FlashOpportunity | null>(null);

  const load = async () => {
    try {
      setStatus(await desktopAPI.getFlashStatus());
    } catch {
      /* wallet/RPC guidance appears elsewhere */
    }
  };
  useEffect(() => {
    void load();
  }, []);

  // Runs one request while the buttons are disabled and reports a failure as a toast.
  const guarded = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } catch (e) {
      toast(describeThrown(e).title, "error");
    } finally {
      setBusy(false);
    }
  };
  const setup = () => guarded(async () => {
    await desktopAPI.requestFlashSetup();
    toast("Flash receiver request opened in your wallet.");
    await load();
  });
  const find = () => guarded(async () => {
    setOpportunity(await desktopAPI.findFlashArb("USDC", amount, "auto"));
  });
  const run = () => guarded(async () => {
    await desktopAPI.requestFlashArb("USDC", amount, "auto");
    toast("Flash arbitrage request opened in your wallet.");
  });

  return (
    <Panel title="Flash arbitrage" icon={<InfoTip label="flash arbitrage">Your wallet deploys an immutable receiver. Runs on Ethereum Sepolia or its local Anvil fork revert below the reviewed profit floor.</InfoTip>}>
      {status ? (
        <>
          <p class="mono">{status.receiver}</p>
          <p>{status.valid ? "Receiver verified." : status.deployed ? "Unexpected code at receiver address." : "Receiver not deployed."}</p>
          {!status.deployed ? (
            <Button variant="pri" onClick={() => void setup()} disabled={busy}>{busy ? "Opening…" : "Set up flash loans"}</Button>
          ) : (
            <>
              <TextField label="USDC amount in base units" value={amount} onInput={setAmount} />
              <Button onClick={() => void find()} disabled={busy}>Find opportunity</Button>
              {opportunity && <p>{opportunity.profitable ? `${opportunity.source}: ${opportunity.NetProfit} base units before network fee.` : opportunity.message}</p>}
              {opportunity?.profitable && <Button variant="pri" onClick={() => void run()} disabled={busy}>Review flash arbitrage</Button>}
            </>
          )}
        </>
      ) : (
        <p>Connect a wallet and a Sepolia or local fork RPC to load flash status.</p>
      )}
    </Panel>
  );
}
