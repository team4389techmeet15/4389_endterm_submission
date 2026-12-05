import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type BridgeTransferView } from "../bridge/api";
import { InfoTip, TextField } from "../ui/controls";
import { describeThrown } from "../lib/errors";
import { toast } from "../state/app";
import { Button } from "../verity/Button";
import { Dropdown } from "../verity/Dropdown";
import { Panel } from "../verity/Panel";
import { Table } from "../verity/Table";

const DESTINATIONS = [
  { id: "Base Sepolia", label: "Base Sepolia" },
  { id: "OP Sepolia", label: "OP Sepolia" },
];

export function BridgeView() {
  const [destination, setDestination] = useState("Base Sepolia");
  const [amount, setAmount] = useState("10000000000000000");
  const [rows, setRows] = useState<BridgeTransferView[]>([]);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    void desktopAPI.getBridgeTransfers().then((x) => setRows(x.transfers)).catch(() => {});
  }, []);

  const send = async () => {
    setBusy(true);
    try {
      await desktopAPI.requestBridgeDeposit(destination, amount);
      toast("Bridge deposit request opened in your wallet.");
    } catch (e) {
      toast(describeThrown(e).title, "error");
    } finally {
      setBusy(false);
    }
  };

  return (
    <Panel title="Cross-chain ETH" icon={<InfoTip label="cross-chain ETH">Deposit test ETH from Sepolia to the same address on Base Sepolia or OP Sepolia.</InfoTip>}>
      <div class="field">
        <span class="field-label">Destination</span>
        <Dropdown options={DESTINATIONS} value={destination} onPick={setDestination} />
      </div>
      <TextField label="Amount in wei" value={amount} onInput={setAmount} />
      <Button variant="pri" onClick={() => void send()} disabled={busy}>{busy ? "Opening…" : "Review bridge deposit"}</Button>
      {rows.length > 0 && (
        <Table columns={[{ label: "Destination" }, { label: "Amount (wei)" }, { label: "Status" }]}>
          {rows.map((x) => (
            <tr key={x.Operation}>
              <td>{x.DestChain}</td>
              <td>{x.Amount}</td>
              <td>{x.Status}</td>
            </tr>
          ))}
        </Table>
      )}
    </Panel>
  );
}
