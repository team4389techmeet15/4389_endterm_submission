import type { ComponentChildren } from "preact";
import { dLong } from "../lib/format";
import { Button } from "./Button";
import { Segmented } from "./Segmented";

export interface GrantDraft {
  kind: string;
  asset: string;
  recipient: string;
  amount: string;
  hours: string;
  expiry: string;
}

const KINDS = [
  { id: "allowance", label: "Allowance" },
  { id: "periodic", label: "Periodic payment" },
  { id: "x402", label: "x402 budget" },
];

const KIND_HELP: Record<string, string> = {
  allowance: "Payments you ask for in chat that fit this allowance are paid from it. Go checks every payment before it is sent.",
  periodic: "Verity pays the recipient once every period without asking, until the deadline passes.",
  x402: "Payments ask by default. You can allow a trusted service to charge up to 0.50 USDC per request and 5 USDC per 24 hours.",
};

// The local time as a datetime-local value, as the reference's dtLocal writes it.
export function dtLocal(ms: number): string {
  const d = new Date(ms);
  const z = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${z(d.getMonth() + 1)}-${z(d.getDate())}T${z(d.getHours())}:${z(d.getMinutes())}`;
}

export function hasPeriod(kind: string): boolean {
  return kind === "periodic" || kind === "x402";
}

export function draftComplete(d: GrantDraft): boolean {
  return !!(d.asset && (d.kind === "x402" || d.recipient.trim()) && d.amount.trim() && d.expiry && (!hasPeriod(d.kind) || d.hours.trim()));
}

// The reference's summary(): the terms about to be approved, in words.
function Summary({ draft }: { draft: GrantDraft }): ComponentChildren {
  const total = parseFloat(draft.amount);
  const ends = new Date(draft.expiry).getTime();
  if (!(total > 0) || !(ends > Date.now())) return "Fill in the fields to see the terms you'll approve.";
  const amount = `${draft.amount.trim()} ${draft.asset}`;
  const until = dLong(new Date(ends));
  if (draft.kind === "allowance") {
    return <>Verity can pay <b>{draft.recipient.trim() || "the recipient"}</b> up to <b>{amount}</b> in total when you ask, until {until}.</>;
  }
  if (draft.kind === "x402") {
    return <>Verity can pay websites and models up to <b>{amount}</b> every <b>{draft.hours} hours</b>, until {until}.</>;
  }
  return <>Verity pays <b>{draft.recipient.trim() || "the recipient"}</b> <b>{amount}</b> every <b>{draft.hours} hours</b>, until {until}.</>;
}

function Field({ id, label, mono, children }: { id: string; label: string; mono?: boolean; children: ComponentChildren }) {
  return (
    <div class={`fi${mono ? " mono" : ""}`}>
      <label for={id}>{label}</label>
      {children}
    </div>
  );
}

// The reference's new-grant card: type, recipient, token, amount, deadline, the terms summary and the approve button.
export function GrantForm({ draft, assets, error, busy, disabled, l2, onChange, onCancel, onSubmit }: {
  draft: GrantDraft; assets: string[]; error: string; busy: boolean; disabled: boolean;
  l2: boolean;
  onChange: (patch: Partial<GrantDraft>) => void; onCancel: () => void; onSubmit: () => void;
}) {
  const periodic = hasPeriod(draft.kind);
  return (
    <div class="gcard" id="gForm" style={{ borderColor: "var(--line2)" }}>
      <div class="gh" style={{ display: "flex", alignItems: "center", marginBottom: "14px" }}>
        <b style={{ fontWeight: 500, fontSize: "14.5px" }}>New grant</b>
        <span class="sp" style={{ flex: 1 }} />
        <Button sm id="gCancel" onClick={onCancel}>Cancel</Button>
      </div>
      <Segmented items={l2 ? KINDS.filter((kind) => kind.id === "x402") : KINDS} value={draft.kind} onChange={(kind) => onChange({ kind })} />
      {l2 && <p class="gexp">On this network, only x402 budgets are available. Other grants work on Sepolia and Anvil.</p>}
      <p class="gexp">{KIND_HELP[draft.kind]}</p>
      <div class="fgrid">
        {draft.kind !== "x402" && (
          <Field id="gd-to" label="Recipient" mono>
            <input id="gd-to" value={draft.recipient} placeholder="0x…" spellcheck={false} maxLength={64}
              onInput={(e) => onChange({ recipient: e.currentTarget.value })} />
          </Field>
        )}
        {draft.kind === "x402" ? <p class="gexp">x402 budgets use USDC.</p> : <Field id="gd-token" label="Token">
          <select id="gd-token" value={draft.asset} onChange={(e) => onChange({ asset: e.currentTarget.value })}>
            {assets.map((symbol) => <option key={symbol} value={symbol}>{symbol}</option>)}
          </select>
        </Field>}
        <Field id="gd-total" label={periodic ? "Amount per period" : "Total amount"}>
          <input id="gd-total" value={draft.amount} placeholder={draft.asset === "USDC" ? "500" : "0.1"} inputMode="decimal" maxLength={78}
            onInput={(e) => onChange({ amount: e.currentTarget.value })} />
        </Field>
        <Field id="gd-deadline" label="Deadline">
          <input id="gd-deadline" type="datetime-local" value={draft.expiry} onInput={(e) => onChange({ expiry: e.currentTarget.value })} />
        </Field>
        {periodic && (
          <Field id="gd-hours" label="Pay every (hours)">
            <input id="gd-hours" value={draft.hours} maxLength={8} inputMode="numeric" onInput={(e) => onChange({ hours: e.currentTarget.value })} />
          </Field>
        )}
      </div>
      <div class="gsum" id="gSum"><Summary draft={draft} /></div>
      {error && <div class="gerr" role="alert">{error}</div>}
      <div style={{ display: "flex", justifyContent: "flex-end", marginTop: "14px" }}>
        <Button variant="pri" id="gGo" disabled={disabled} onClick={onSubmit}>
          {busy ? "Waiting for your wallet…" : "Approve in wallet"}
        </Button>
      </div>
    </div>
  );
}
