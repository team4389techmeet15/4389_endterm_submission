import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type GetStatusResponse, type RowState, type StatusRow } from "../bridge/api";
import { describeThrown, type ErrorCopy } from "../lib/errors";
import { useStore } from "../lib/store";
import { openSettings, store } from "../state/app";
import { Badge } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { Banner } from "../ui/feedback";

const areaLabel: Record<StatusRow["area"], string> = {
  assistant: "Assistant",
  privacy: "Privacy",
  network: "Network",
  wallet: "Wallet",
  payment_checks: "Payment checks",
};

const areaOrder = ["assistant", "privacy", "network", "wallet", "payment_checks"] as const;

export const stateText: Record<RowState, string> = {
  ready: "Ready",
  starting: "Starting",
  needs_setup: "Needs setup",
  stopped: "Stopped",
  set_up: "Set up",
  not_answering: "Not answering",
  not_trusted: "Not trusted",
};

export const stateTone: Record<RowState, "success" | "warning" | "neutral"> = {
  ready: "success",
  starting: "warning",
  needs_setup: "warning",
  stopped: "neutral",
  set_up: "neutral",
  not_answering: "warning",
  not_trusted: "warning",
};

const RECHECK_MS = 2000;

export interface StatusState {
  status: GetStatusResponse | null;
  error: ErrorCopy | null;
  retry: () => void;
  // A call that changes a service answers with the new status, and the page shows that answer.
  apply: (res: GetStatusResponse) => void;
}

function anyStarting(res: GetStatusResponse): boolean {
  return res.rows.some((r) => r.state === "starting") || res.services.some((s) => s.state === "starting");
}

// One status answer per page. The Status rows and each part that shows a service's state read the
// same answer, so the page asks Go once.
export function useStatus(): StatusState {
  const [status, setStatus] = useState<GetStatusResponse | null>(null);
  const [error, setError] = useState<ErrorCopy | null>(null);
  const [attempt, setAttempt] = useState(0);
  // The rows come from what is saved, so a save made on this page (a new network, another model)
  // makes every row on screen out of date.
  const settings = useStore(store, (s) => s.settings);
  // Only the newest answer is shown: a look that started before a change answered must not undo it.
  const generation = useRef(0);

  useEffect(() => {
    const mine = ++generation.current;
    desktopAPI.getStatus().then(
      (res) => {
        if (generation.current === mine) {
          setStatus(res);
          setError(null);
        }
      },
      (err: unknown) => {
        if (generation.current === mine) {
          setError(describeThrown(err));
        }
      }
    );
    return () => {
      generation.current += 1;
    };
  }, [attempt, settings]);

  // A row or service that says "Starting" changes without any click, so look again until none is
  // left. A failed look stops the loop, and the banner offers Try again.
  useEffect(() => {
    if (!status || error || !anyStarting(status)) {
      return;
    }
    const timer = window.setTimeout(() => setAttempt((n) => n + 1), RECHECK_MS);
    return () => window.clearTimeout(timer);
  }, [status, error]);

  return {
    status,
    error,
    retry: () => setAttempt((n) => n + 1),
    apply: (res) => {
      generation.current += 1;
      setStatus(res);
      setError(null);
    },
  };
}

export function StatusPanel({ status, error, retry }: StatusState) {
  // A failed look keeps the last answer on screen, and the banner says it is old. The look-again
  // loop stops on a failure, so without this button a "Starting" row would stay forever.
  const failure = error && (
    <Banner
      tone="error"
      title={status ? "Status could not be updated." : "Status is not available."}
      live
      actions={
        <Button size="sm" onClick={retry}>
          Try again
        </Button>
      }
    >
      {status ? "The rows below show the last answer." : error.title}
    </Banner>
  );

  if (failure && !status) {
    return failure;
  }

  // Until the answer arrives the card holds one row per area, so the sections below do not jump
  // when a link has already scrolled to one of them.
  if (!status) {
    return (
      <div class="card" role="list" aria-busy="true" aria-label="Status">
        {areaOrder.map((area) => (
          <div class="row" role="listitem" key={area}>
            <div class="row-main">
              <div class="row-text">
                <p class="row-title">{areaLabel[area]}</p>
                <p class="field-help">Checking</p>
              </div>
            </div>
          </div>
        ))}
      </div>
    );
  }

  return (
    <>
      {failure}
      <div class="card" role="list" aria-label="Status">
        {status.rows.map((row) => {
          const label = areaLabel[row.area];
          return (
            <div class="row" role="listitem" key={row.area}>
              <div class="row-main">
                <div class="row-text">
                  <p class="row-title">
                    {label}
                    <Badge tone={stateTone[row.state]}>{stateText[row.state]}</Badge>
                  </p>
                  <p class="field-help">{row.message}</p>
                </div>
                <div class="row-actions">
                  <button type="button" class="quiet-link" aria-label={`Fix ${label}`} onClick={() => openSettings(row.section)}>
                    Fix
                  </button>
                </div>
              </div>
            </div>
          );
        })}
      </div>
    </>
  );
}
