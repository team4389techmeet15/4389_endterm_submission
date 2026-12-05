import type { X402PaymentView } from "../bridge/api";
import { desktopAPI } from "../bridge/api";
import { describeError } from "../lib/errors";
import { Button } from "./Button";

export type DuePayments = Awaited<ReturnType<typeof desktopAPI.payDue>>;

// Recent x402 payments, as Go lists them: amount, what it bought, how it settled and who confirmed it.
export function X402Summary({ payments }: { payments: X402PaymentView[] }) {
  return (
    <div class="gcard">
      <p class="gexp">Recent x402 payments</p>
      <ul>
        {payments.slice(0, 10).map((p) => (
          <li key={p.id}>
            <p>{p.amount} {p.asset} for {p.kind === "model" ? "a model reply" : p.kind === "search" ? "a search" : "a page"} from {p.origin}</p>
            <p class="field-help">
              {p.status === "settled" ? "Confirmed on chain"
                : p.expiredUnused ? "Not paid. The permission expired and the chain shows no payment."
                : p.merchantStatus === "reported" ? "Merchant reported payment. Waiting for chain confirmation."
                : p.merchantStatus === "failed" ? "Merchant reported a failure. Chain outcome unknown."
                : "Authorized. Chain outcome unknown."}
              {p.confirmed ? ", confirmed by you" : ", within the automatic limit"}
            </p>
            {p.settlementTx && <p class="address mono">{p.settlementTx}</p>}
          </li>
        ))}
      </ul>
    </div>
  );
}

// The result of Pay due: how many periods were paid, which were skipped and why.
export function DueSummary({ result }: { result: DuePayments }) {
  return (
    <div class="gcard" aria-live="polite">
      <p class="gexp">
        {result.payments.length === 0 ? "No payments were due." : `${result.payments.length} due payment results.`}
        {result.skippedCount > 0 && ` ${result.skippedCount} schedules skipped.`}
        {result.incomplete && " The payment check ended early."}
      </p>
      {(result.skipReasons ?? []).map((reason, i) => <p class="field-help" key={i}>Skipped: {reason}.</p>)}
      {result.payments.length > 0 && (
        <ul>
          {result.payments.map((payment) => (
            <li key={payment.grantId}>
              <p>{payment.status === "submitted" ? "Submitted" :
                payment.status === "pending" ? "Broadcast not acknowledged" : "Payment refused"}</p>
              {payment.txHash && <p class="address mono">{payment.txHash}</p>}
              {payment.simulationMode === "rpc_simulate_v1" && <p class="field-help">RPC-trusted simulation</p>}
              {payment.code && <p class="field-help">{describeError(payment.code).title}</p>}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// Pay due: the fee cap field and the button that submits every due period now.
export function DueForm({ feeCap, busy, disabled, onFeeCap, onPay }: {
  feeCap: string; busy: boolean; disabled: boolean; onFeeCap: (v: string) => void; onPay: () => void;
}) {
  return (
    <div class="gcard">
      <div class="fi">
        <label for="gd-feecap">Maximum fee per transaction (ETH)</label>
        <input id="gd-feecap" value={feeCap} placeholder="0.01" maxLength={78} onInput={(e) => onFeeCap(e.currentTarget.value)} />
      </div>
      <p class="gexp">
        Due periods are paid automatically every minute while the app runs, with a 0.005 ETH cap. Pay Due submits them now with the cap above.
      </p>
      <div style={{ display: "flex", justifyContent: "flex-end", marginTop: "14px" }}>
        <Button sm disabled={!feeCap.trim() || disabled} onClick={onPay}>
          {busy ? "Paying…" : "Pay due"}
        </Button>
      </div>
    </div>
  );
}
