import { useState } from "preact/hooks";
import { desktopAPI, type LocalnetMode, type NetworkPresetId, type RPCProfileView, type ServiceView } from "../bridge/api";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { refreshSettings } from "../state/app";
import { Badge } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { Banner, PendingNote } from "../ui/feedback";
import { IconGlobe, IconLaptop } from "../ui/icons";
import { MainnetCopySetup } from "./MainnetCopySetup";
import { RpcEditor } from "./SettingsParts";
import type { StatusState } from "./StatusPanel";

// Design 4.3. The rows are buttons, not a choice with a default: DA-13 requires a network the user
// picks, so nothing is picked until the user clicks and approves the system dialog.

export const PUBLIC_PRESET = "Public test network";
export const OWN_PRESET = "Your own network provider";
export const LOCAL_PRESET = "Local test network (this Mac)";
const PUBLIC_ORIGIN = "https://ethereum-sepolia-rpc.publicnode.com";

export type NetworkChoice = NetworkPresetId | "own";

type Feedback = { preset: NetworkPresetId; error?: ErrorCopy; note?: string };

// The local test network comes from a bundled service. Until the status says that service exists,
// its row says it needs setup, and a failed status answer counts the same. undefined: no answer yet.
function localnetService({ status, error }: StatusState): ServiceView | null | undefined {
  if (status) {
    return status.services.find((s) => s.service === "localnet") ?? null;
  }
  return error ? null : undefined;
}

// The same mark as a model row: a globe for a network that leaves this Mac, a laptop for one that stays.
function Glyph({ hosted }: { hosted: boolean }) {
  return (
    <span class={`row-glyph ${hosted ? "is-hosted" : "is-local"}`} aria-hidden="true">
      {hosted ? <IconGlobe size={15} /> : <IconLaptop size={15} />}
    </span>
  );
}

export function NetworkPresets({
  status,
  onActivated,
}: {
  status: StatusState;
  onActivated: (profile: RPCProfileView, choice: NetworkChoice) => void;
}) {
  const [busy, setBusy] = useState<NetworkPresetId | null>(null);
  const [feedback, setFeedback] = useState<Feedback | null>(null);
  const [modeBusy, setModeBusy] = useState(false);
  const [modeError, setModeError] = useState<ErrorCopy | null>(null);
  const [ownOpen, setOwnOpen] = useState(false);
  const localnet = localnetService(status);
  const localnetUsable = !!localnet && localnet.state !== "needs_setup";

  const localnetActive = localnet?.mode === "included";
  const mainnetCopy = status.status?.localnetMode === "mainnet_copy";
  const localnetPort = status.status?.localnetPort;

  async function setLocalnetMode(mode: LocalnetMode): Promise<void> {
    setModeBusy(true);
    setModeError(null);
    try {
      if (mode === "mainnet_copy") {
        const captured = await desktopAPI.captureSecret({ kind: "fork_source_url" });
        if (!captured.confirmed || !captured.secretDraftId) {
          return;
        }
        status.apply(await desktopAPI.setLocalnetMode({ mode, sourceDraftId: captured.secretDraftId }));
      } else {
        status.apply(await desktopAPI.setLocalnetMode({ mode }));
      }
      await refreshSettings();
    } catch (err) {
      const code = errorCode(err);
      if (code !== "canceled") {
        setModeError(describeThrown(err, { kind: "rpc" }));
        status.retry();
      }
      if (code.startsWith("keychain_")) {
        void refreshSettings();
      }
    } finally {
      setModeBusy(false);
    }
  }

  async function use(preset: NetworkPresetId): Promise<void> {
    setBusy(preset);
    setFeedback(null);
    try {
      const res = await desktopAPI.activateNetworkPreset({ preset });
      if (!res.activated || !res.profile) {
        setFeedback({ preset, note: "Canceled in the system dialog. Nothing was saved." });
        return;
      }
      await refreshSettings();
      onActivated(res.profile, preset);
    } catch (err) {
      setFeedback({ preset, error: describeThrown(err, { kind: "rpc", ...(preset === "sepolia-public" ? { origin: PUBLIC_ORIGIN } : {}) }) });
      if (errorCode(err).startsWith("keychain_")) {
        void refreshSettings();
      }
    } finally {
      setBusy(null);
    }
  }

  function extra(preset: NetworkPresetId) {
    if (busy === preset) {
      return (
        <div class="row-extra">
          <PendingNote />
        </div>
      );
    }
    if (feedback?.preset !== preset) {
      return null;
    }
    return (
      <div class="row-extra">
        {feedback.error && (
          <Banner tone="error" title={feedback.error.title} live>
            {feedback.error.detail}
          </Banner>
        )}
        {feedback.note && (
          <p class="field-help" role="status">
            {feedback.note}
          </p>
        )}
      </div>
    );
  }

  return (
    <div class="card" role="list" aria-label="Network presets">
      <div class="row" role="listitem">
        <div class="row-main">
          <Glyph hosted />
          <div class="row-text">
            <p class="row-title">{PUBLIC_PRESET}</p>
            <p class="field-help">
              Sepolia, Ethereum's free test network, through publicnode.com. publicnode.com can see your IP address and what the app looks up. Turn on Tor to hide your IP address.
            </p>
          </div>
          <div class="row-actions">
            <Button size="sm" busy={busy === "sepolia-public"} disabled={!!busy || modeBusy} onClick={() => void use("sepolia-public")} aria-label={`Use ${PUBLIC_PRESET}`}>
              Use
            </Button>
          </div>
        </div>
        {extra("sepolia-public")}
      </div>

      <div class={`row${ownOpen ? " is-open" : ""}`} role="listitem">
        <div class="row-main">
          <Glyph hosted />
          <div class="row-text">
            <p class="row-title">{OWN_PRESET}</p>
            <p class="field-help">
              Any supported test network, through a provider you choose. The provider can see your IP address and
              what the app looks up.
            </p>
          </div>
          {!ownOpen && (
            <div class="row-actions">
              <Button size="sm" disabled={!!busy || modeBusy} onClick={() => setOwnOpen(true)} aria-label={`Use ${OWN_PRESET}`}>
                Use
              </Button>
            </div>
          )}
        </div>
        {ownOpen && (
          <div class="row-extra">
            <RpcEditor
              onCancel={() => setOwnOpen(false)}
              onActivated={(profile) => {
                setOwnOpen(false);
                onActivated(profile, "own");
              }}
            />
          </div>
        )}
      </div>

      <div class="row" role="listitem">
        <div class="row-main">
          <Glyph hosted={false} />
          <div class="row-text">
            <p class="row-title">
              {LOCAL_PRESET}
              {localnet !== undefined && !localnetUsable && <Badge tone="warning">Needs setup</Badge>}
            </p>
            <p class="field-help">A private test chain on this Mac. Its ETH has no value.</p>
            <p class="field-help">
              {localnet === undefined
                ? "Checking"
                : (localnet?.message ?? "The local test network is not set up yet.")}
            </p>
          </div>
          <div class="row-actions">
            <Button
              size="sm"
              busy={busy === "localnet"}
              disabled={!!busy || modeBusy || !localnetUsable}
              onClick={() => void use("localnet")}
              aria-label={`Use ${LOCAL_PRESET}`}
            >
              Use
            </Button>
          </div>
        </div>
        {extra("localnet")}
        {localnetActive && (
          <div class="row-extra">
            <p class="field-help">
              {mainnetCopy
                ? "Local network mode is set to mainnet copy."
                : "The archive provider receives the mainnet reads used to build and run the copy. Enter its HTTPS URL in the macOS secure prompt."}
            </p>
            <Button
              size="sm"
              busy={modeBusy}
              disabled={!!busy || modeBusy || !!status.error || (!mainnetCopy && localnet.state === "starting")}
              onClick={() => void setLocalnetMode(mainnetCopy ? "plain" : "mainnet_copy")}
            >
              {mainnetCopy ? "Use plain local network" : "Use mainnet copy"}
            </Button>
            {modeError && (
              <Banner tone="error" title={modeError.title} live>
                {modeError.detail}
              </Banner>
            )}
            {mainnetCopy && localnetPort && (
              <MainnetCopySetup port={localnetPort} restarted={status.status?.localnetNotice === "copy_restarted"} />
            )}
          </div>
        )}
      </div>
    </div>
  );
}
