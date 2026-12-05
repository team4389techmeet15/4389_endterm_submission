import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type ContactView, type PrivacyDetectorView } from "../bridge/api";
import { describeThrown, errorCode, errorMessage, type ErrorCopy } from "../lib/errors";
import { useStore } from "../lib/store";
import { navigate, store, toast } from "../state/app";
import { Badge, TextField, Toggle } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { Banner, InlineConfirm } from "../ui/feedback";
import { ChangeError, ServiceControl, ServiceState, useChange, useFoundServices } from "./AdvancedSettings";
import { fieldInfo } from "./fieldInfo";
import { stateText, type StatusState } from "./StatusPanel";

// The badge of a live check of the user's own detector that did not pass, in the words of Go's
// status row for it (ownDetectorState in internal/app/services.go).
function failedCheckBadge(state: string): string {
  switch (state) {
    case "loading":
      return stateText.starting;
    case "untrusted":
    case "mismatch":
      return stateText.not_trusted;
    case "error":
      return stateText.needs_setup;
  }
  return stateText.not_answering;
}

// A canceled system dialog sent nothing, so it is a plain note and not an error.
function report(err: unknown): void {
  toast(describeThrown(err).title, errorCode(err) === "canceled" ? "neutral" : "error");
}

// Design 3.2 and 4.5, as the user set them: with a hosted default model, name protection is
// always on (Go starts the included detector and refuses Off), and only who runs it is a choice.
// With a model on this Mac, checking those chats is optional. Payment follow-ups are always on.
export function PrivacyDetectorPanel({ status }: { status: StatusState }) {
  const settings = useStore(store, (s) => s.settings);
  const hosted = !!settings?.models.find((m) => m.isDefault)?.isHosted;
  const detector = status.status?.services.find((s) => s.service === "detector");
  const found = useFoundServices();
  const [view, setView] = useState<PrivacyDetectorView | null>(null);
  const [loadError, setLoadError] = useState<ErrorCopy | null>(null);
  const [pairing, setPairing] = useState(false);
  const localChange = useChange();
  const on = !!detector && detector.mode !== "off";
  const notAnswering = detector?.mode === "own" && !!view?.paired && view.state !== "ready";

  // A change of who runs the detector, or of its address, is checked again.
  useEffect(() => {
    desktopAPI
      .getPrivacyDetector()
      .then(setView)
      .catch((err: unknown) => setLoadError(describeThrown(err)));
  }, [detector?.mode, detector?.ownAddr]);

  async function pair(): Promise<void> {
    setPairing(true);
    try {
      // Port 0 pairs the detector on the address saved with it.
      setView(await desktopAPI.pairPrivacyDetector({ port: 0 }));
      status.retry();
      toast("Your privacy detector is paired.");
    } catch (err) {
      report(err);
    } finally {
      setPairing(false);
    }
  }

  // Checking chats with a model on this Mac needs the detector running, and stops it again when off.
  function setLocal(want: boolean): void {
    void localChange.run(async () => {
      status.apply(await desktopAPI.setDetectorLocalChats({ localChats: want }));
      setView((v) => (v ? { ...v, localChats: want, enabled: want } : v));
      if (want && detector?.mode === "off") {
        status.apply(await desktopAPI.setServiceMode({ service: "detector", mode: "included", ownAddr: "" }));
      } else if (!want && detector?.mode === "included") {
        status.apply(await desktopAPI.setServiceMode({ service: "detector", mode: "off", ownAddr: "" }));
      }
    });
  }

  const detectorState = detector && on && (
    <div class="service-switch">
      {notAnswering ? (
        <p class="field-help" role="status">
          <Badge tone="warning">{failedCheckBadge(view.state)}</Badge> {view.message}
        </p>
      ) : (
        !hosted && <ServiceState view={detector} status={status} />
      )}
      {/* Pairing applies only to a detector the user runs (design 8.2). */}
      {detector.mode === "own" && (
        <Button size="sm" busy={pairing} onClick={() => void pair()}>
          {view?.paired ? "Pair again" : "Pair"}
        </Button>
      )}
    </div>
  );

  return (
    <div class="editor">
      {hosted ? (
        detector && (
          <ServiceControl
            view={detector}
            status={status}
            found={found.find((f) => f.service === "detector")}
            label="Protect names in hosted chats"
            noOff
          >
            {detectorState}
          </ServiceControl>
        )
      ) : (
        <>
          <Toggle
            label="Check chats with models on this Mac"
            info={fieldInfo.localPrivacy}
            checked={!!view?.localChats}
            disabled={!view || !detector || localChange.busy}
            onChange={setLocal}
          />
          {view?.localChats && detectorState}
          <ChangeError error={localChange.error} />
        </>
      )}
      {loadError && <Banner tone="error" title={loadError.title} />}
    </div>
  );
}

