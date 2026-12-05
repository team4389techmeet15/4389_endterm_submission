import { useEffect, useState } from "preact/hooks";
import type { GrantView } from "../bridge/api";
import { grantUsageProgress } from "../lib/grantUsage";
import { dLong, dur, short, tHM } from "../lib/format";
import { ActionRecordView, RecordButton, RecordToggle } from "../views/ActionRecordView";
import { Button } from "./Button";
import { periodName } from "./ComposerChips";

type Pill = [cls: string, label: string];

const STATUS_PILLS: Record<string, Pill> = {
  active: ["ok", "Active"],
  expired: ["no", "Expired"],
  revoked: ["no", "Revoked"],
  revoke_pending: ["wait", "Revoke pending"],
  owner_not_delegated: ["bad", "Smart account not active"],
};

// The reference's gState for a GrantView: Go's status, or the expiry time when Go gives none.
export function grantPill(g: GrantView): Pill {
  const known = g.status ? STATUS_PILLS[g.status] : undefined;
  if (known) return known;
  return g.expiresAt * 1000 > Date.now() ? STATUS_PILLS.active! : STATUS_PILLS.expired!;
}

export function grantTypeLabel(kind: string): string {
  return kind === "periodic" ? "Periodic payment" : kind === "x402" ? "x402 budget" : "Allowance";
}

// A live countdown to a time in milliseconds, in the reference's [data-cd] style.
export function Countdown({ until }: { until: number }) {
  const [, tick] = useState(0);
  useEffect(() => {
    const id = window.setInterval(() => tick((n) => n + 1), 1000);
    return () => window.clearInterval(id);
  }, []);
  return <span>{dur(until - Date.now())}</span>;
}

// The record of a grant request: what you asked, what you approved and what the wallet returned.
export function GrantRecord({ operationId, label }: { operationId: string; label?: string }) {
  const [open, setOpen] = useState(false);
  return (
    <div class="msg-record">
      <RecordButton open={open} onToggle={() => setOpen((value) => !value)} {...(label ? { label } : {})} />
      {open && <ActionRecordView scope={operationId} />}
    </div>
  );
}

function Token({ asset }: { asset: string }) {
  return (
    <>
      <i class="tkk" style={{ "--c": asset === "USDC" ? "#2f74e8" : "#6f68e8" }} />
      {asset}
    </>
  );
}

function limits(g: GrantView) {
  const ends = new Date(g.expiresAt * 1000);
  return (
    <div class="glim">
      <span><small>Token</small><Token asset={g.asset} /></span>
      {g.kind === "x402" ? (
        <span><small>Budget</small>{g.amount} per {periodName(g.periodSeconds ?? 0)}</span>
      ) : g.periodSeconds ? (
        <span><small>Pays</small>{g.amount} every {periodName(g.periodSeconds)}</span>
      ) : (
        <span><small>Total</small>{g.amount}</span>
      )}
      <span><small>Deadline</small>{dLong(ends)}, {tHM(ends)}</span>
    </div>
  );
}

// Shows grant limits and verified spending in the reference card layout.
export function GrantCard({ grant, revoking, disabled, onRevoke }: {
  grant: GrantView; revoking: boolean; disabled: boolean; onRevoke: () => void;
}) {
  const [pillClass, pillLabel] = grantPill(grant);
  const active = pillLabel === "Active";
  const x402 = grant.kind === "x402";
  const canRevoke = grant.status !== "revoked" && grant.status !== "revoke_pending" && grant.recipients.length === (x402 ? 0 : 1);
  const ends = grant.expiresAt * 1000;
  const usage = grantUsageProgress(grant.usage);
  return (
    <div class={`gcard ${active ? "" : "off"}`} data-g={grant.id} role="listitem">
      <div class="gh">
        <span class="gtype">{grantTypeLabel(grant.kind)}</span>
        <span>{short(grant.recipients[0] ?? "Any website or model")}</span>
        <span class={`pill ${pillClass}`}><i />{pillLabel}</span>
        <span class="sp" />
        {canRevoke && (
          <Button sm variant="danger" disabled={disabled || revoking} onClick={onRevoke}>
            {revoking ? "Revoking…" : "Revoke"}
          </Button>
        )}
      </div>
      {limits(grant)}
      <div class="gpl"><span>{usage?.label ?? "Usage unavailable"}</span><span>{usage ? `${usage.remaining} ${grant.asset} left` : "—"}</span></div>
      <div class={`gprog${usage ? "" : " unavailable"}`} role={usage ? "progressbar" : "img"}
        aria-label={usage ? "Grant spending" : "Grant spending unavailable"} aria-valuemin={usage ? 0 : undefined} aria-valuemax={usage ? 100 : undefined}
        aria-valuenow={usage?.percent} aria-valuetext={usage ? `${usage.spent} ${grant.asset} spent, ${usage.remaining} ${grant.asset} left${usage.periodSeconds ? " this period" : ""}` : undefined}>
        <i style={{ width: `${usage?.percent ?? 0}%` }} />
      </div>
      <div class="gstats">
        <div><small>{usage?.periodSeconds ? "Spent this period" : "Spent"}</small><b>{usage?.spent ?? "—"}</b></div>
        <div><small>{usage?.periodSeconds ? "Left this period" : "Left"}</small><b>{usage?.remaining ?? "—"}</b></div>
        <div><small>Starts</small><b>{dLong(new Date(grant.startsAt * 1000))}</b></div>
        <div><small>Ends in</small><b>{Date.now() > ends ? "Ended" : <Countdown until={ends} />}</b></div>
      </div>
      {grant.recipients.length > 1 && grant.recipients.map((address) => <p class="address mono" key={address}>{address}</p>)}
      {grant.delegate && (
        <p class="gexp">
          {x402 ? "Authorized by delegate " : "Paid automatically by delegate "}<span class="address mono">{grant.delegate}</span>.
          {!x402 && " Keep some ETH on it for network fees."}
        </p>
      )}
      <GrantRecord operationId={grant.id} />
      {grant.revokeActionId && <RecordToggle scope={grant.revokeActionId} label="Record of the call" />}
    </div>
  );
}
