import { useEffect, useRef, useState } from "preact/hooks";
import {
  desktopAPI,
  type CheckConnectionRequest,
  type CheckConnectionResponse,
  type ModelConnectionView,
  type RPCProfileView,
} from "../bridge/api";
import { useStore } from "../lib/store";
import { describeConnection } from "../lib/format";
import { describeThrown, errorCode, type ErrorContext } from "../lib/errors";
import { refreshConversations, refreshSettings, store, toast } from "../state/app";
import { Badge, TextField, Toggle } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { Banner, InlineConfirm, PendingNote } from "../ui/feedback";
import { IconGlobe, IconLaptop } from "../ui/icons";
import { StreamingPrivacyNote } from "./ModelEditor";
import { fieldInfo } from "./fieldInfo";

type RowMode = "view" | "edit" | "confirm-remove";

type CheckState =
  | { phase: "idle" }
  | { phase: "checking" }
  | { phase: "ok"; message: string }
  | { phase: "failed"; title: string };

function isLoopbackOrigin(origin: string): boolean {
  try {
    const u = new URL(origin);
    return u.protocol === "http:" && (u.hostname === "127.0.0.1" || u.hostname === "[::1]");
  } catch {
    return false;
  }
}

// A row on this Mac checks itself when it appears. A row that leaves the Mac waits for a click,
// because an automatic check would tell the provider each time Settings opens (design 4.2).
function useConnectionCheck(
  local: boolean,
  run: (req: CheckConnectionRequest) => Promise<CheckConnectionResponse>,
  id: string,
  ctx: ErrorContext
): [CheckState, () => void] {
  const [state, setState] = useState<CheckState>(local ? { phase: "checking" } : { phase: "idle" });
  // Only the latest check writes the row, and nothing writes it once the row is gone.
  const generation = useRef(0);

  async function start(automatic: boolean): Promise<void> {
    generation.current += 1;
    const mine = generation.current;
    setState({ phase: "checking" });
    try {
      const res = await run({ id, automatic });
      if (generation.current === mine) {
        setState({ phase: "ok", message: res.message });
      }
    } catch (err) {
      if (generation.current !== mine) {
        return;
      }
      // Go has the last word on what counts as this Mac, for example a local server that
      // forwards to a provider. Such a row then waits for a click like any hosted row.
      if (automatic && errorCode(err) === "check_needs_click") {
        setState({ phase: "idle" });
      } else {
        setState({ phase: "failed", title: describeThrown(err, ctx).title });
      }
    }
  }

  useEffect(() => {
    if (local) {
      void start(true);
    }
    return () => {
      generation.current += 1;
    };
  }, []);

  return [state, () => void start(false)];
}

function CheckLine({ state }: { state: CheckState }) {
  if (state.phase === "idle") {
    return null;
  }
  return (
    <p class="row-sub" role="status">
      {state.phase === "checking" && <Badge>Checking</Badge>}
      {state.phase === "ok" && (
        <>
          <Badge tone="success">Connected</Badge> <span>{state.message}</span>
        </>
      )}
      {state.phase === "failed" && (
        <>
          <Badge tone="danger">Check failed</Badge> <span>{state.title}</span>
        </>
      )}
    </p>
  );
}

// A local row that answered, or is still checking by itself, needs no button. A hosted row always has
// one, and so does a local row that failed or that Go sent back to wait for a click.
function needsCheckButton(local: boolean, state: CheckState): boolean {
  return !local || state.phase === "failed" || state.phase === "idle";
}

function CheckButton({ label, state, onCheck }: { label: string; state: CheckState; onCheck: () => void }) {
  const again = state.phase === "ok" || state.phase === "failed";
  return (
    <Button
      size="sm"
      variant="quiet"
      busy={state.phase === "checking"}
      onClick={onCheck}
      aria-label={again ? `Check ${label} again` : `Check ${label}`}
    >
      {again ? "Check again" : "Check"}
    </Button>
  );
}

export function ModelRow({ model }: { model: ModelConnectionView }) {
  const settings = useStore(store, (s) => s.settings);
  const d = describeConnection(settings, model);
  const [mode, setMode] = useState<RowMode>("view");
  const [label, setLabel] = useState(model.label);
  const [stream, setStream] = useState(model.streamEnabled);
  const [pending, setPending] = useState<"save" | "default" | "remove" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const local = !d.hosted;
  const [check, runCheck] = useConnectionCheck(local, desktopAPI.checkModelConnection, model.id, {
    origin: model.safeOrigin,
    hosted: d.hosted,
    kind: "model",
  });

  async function save(): Promise<void> {
    setPending("save");
    setError(null);
    try {
      await desktopAPI.updateModelOptions({ connectionId: model.id, label: label.trim(), streamEnabled: stream });
      await refreshSettings();
      setMode("view");
    } catch (err) {
      setError(describeThrown(err).title);
    } finally {
      setPending(null);
    }
  }

  async function makeDefault(): Promise<void> {
    setPending("default");
    setError(null);
    try {
      const res = await desktopAPI.setDefaultModel({ connectionId: model.id });
      await refreshSettings();
      void refreshConversations();
      toast(res.updated ? `New chats now use ${model.label}.` : "Default unchanged.");
    } catch (err) {
      setError(describeThrown(err).title);
    } finally {
      setPending(null);
    }
  }

  async function remove(): Promise<void> {
    setPending("remove");
    setError(null);
    try {
      const res = await desktopAPI.removeModel({ connectionId: model.id });
      if (res.removed) {
        await refreshSettings();
        void refreshConversations();
        toast(`${model.label} removed.`);
      } else {
        setMode("view");
        toast("Removal canceled. Nothing changed.");
      }
    } catch (err) {
      setError(describeThrown(err).title);
    } finally {
      setPending(null);
    }
  }

  return (
    <div class={`row${mode !== "view" ? " is-open" : ""}`}>
      <div class="row-main">
        <span class={`row-glyph ${d.hosted ? "is-hosted" : "is-local"}`} aria-hidden="true">
          {d.hosted ? <IconGlobe size={15} /> : <IconLaptop size={15} />}
        </span>
        <div class="row-text">
          <p class="row-title">
            {model.label}
            {model.isDefault && <Badge tone="accent">Default</Badge>}
            <Badge tone={d.hosted ? "hosted" : "local"}>{d.hosted ? "Hosted" : "Local"}</Badge>
          </p>
          <p class="row-sub">
            <span class="mono">{model.safeOrigin}</span>
            <span aria-hidden="true"> · </span>
            <span class="mono">{model.modelId}</span>
            {model.hasCredential && <span> · key in Keychain</span>}
            {d.remoteStreaming && <span> · streaming</span>}
          </p>
          <CheckLine state={check} />
        </div>
        {mode === "view" && (
          <div class="row-actions">
            {needsCheckButton(local, check) && <CheckButton label={model.label} state={check} onCheck={runCheck} />}
            {!model.isDefault && (
              <Button size="sm" variant="quiet" busy={pending === "default"} onClick={() => void makeDefault()}>
                Make default
              </Button>
            )}
            <Button size="sm" onClick={() => setMode("edit")} aria-label={`Edit ${model.label}`}>
              Edit
            </Button>
          </div>
        )}
      </div>
      {pending === "default" && (
        <div class="row-extra">
          <PendingNote />
        </div>
      )}
      {mode === "edit" && (
        <div class="row-extra row-form">
          <TextField label="Name" info={fieldInfo.connectionName} value={label} maxLength={80} onInput={setLabel} />
          {d.hosted && (
            <Toggle
              label="Show replies as they are written"
              info={fieldInfo.streaming}
              checked={stream}
              onChange={setStream}
              description={stream ? "On for a hosted endpoint." : "Off: the hosted provider returns each reply in one response."}
            />
          )}
          {d.hosted && stream && <StreamingPrivacyNote />}
          <p class="field-help">
            To change the endpoint, model or key, add a new connection. Changing the destination would make this
            connection's conversations read-only.
          </p>
          <div class="row-form-actions">
            <Button size="sm" variant="destructive-quiet" onClick={() => setMode("confirm-remove")}>
              Remove
            </Button>
            <span class="spacer" />
            <Button size="sm" variant="quiet" onClick={() => { setMode("view"); setLabel(model.label); setStream(model.streamEnabled); }}>
              Cancel
            </Button>
            <Button size="sm" variant="primary" busy={pending === "save"} disabled={!label.trim()} onClick={() => void save()}>
              Save
            </Button>
          </div>
        </div>
      )}
      {mode === "confirm-remove" && (
        <div class="row-extra">
          {pending === "remove" ? (
            <PendingNote />
          ) : (
            <InlineConfirm
              destructive
              message={`Remove ${model.label}?`}
              detail={`Conversations that use it stay readable but become read-only.${model.hasCredential ? " Its API key is deleted from Keychain." : ""}`}
              confirmLabel="Remove"
              onCancel={() => setMode("edit")}
              onConfirm={() => void remove()}
            />
          )}
        </div>
      )}
      {error && (
        <div class="row-extra">
          <Banner tone="error" title={error} live />
        </div>
      )}
    </div>
  );
}

export function RpcRow({ rpc }: { rpc: RPCProfileView }) {
  const [confirming, setConfirming] = useState(false);
  const [pending, setPending] = useState<"active" | "remove" | null>(null);
  const local = isLoopbackOrigin(rpc.safeOrigin);
  const [check, runCheck] = useConnectionCheck(local, desktopAPI.checkRPCProfile, rpc.id, {
    origin: rpc.safeOrigin,
    kind: "rpc",
  });

  async function makeActive(): Promise<void> {
    setPending("active");
    try {
      const res = await desktopAPI.setActiveRPC({ profileId: rpc.id });
      await refreshSettings();
      toast(res.updated ? `${rpc.label} is now the active network.` : "Active network unchanged.");
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setPending(null);
    }
  }

  async function remove(): Promise<void> {
    setPending("remove");
    try {
      const res = await desktopAPI.removeRPC({ profileId: rpc.id });
      await refreshSettings();
      toast(res.removed ? `${rpc.label} removed.` : "Removal canceled. Nothing changed.");
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setPending(null);
      setConfirming(false);
    }
  }

  return (
    <div class="row">
      <div class="row-main">
        <div class="row-text">
          <p class="row-title">
            {rpc.label}
            {rpc.isActive && <Badge tone="accent">Active</Badge>}
            {rpc.label !== rpc.chainName && <Badge>{rpc.chainName}</Badge>}
          </p>
          <p class="row-sub">
            <span class="mono">{rpc.safeOrigin}</span>
          </p>
          <CheckLine state={check} />
        </div>
        {!confirming && (
          <div class="row-actions">
            {needsCheckButton(local, check) && <CheckButton label={rpc.label} state={check} onCheck={runCheck} />}
            {!rpc.isActive && (
              <Button size="sm" variant="quiet" busy={pending === "active"} onClick={() => void makeActive()}>
                Make active
              </Button>
            )}
            <Button size="sm" variant="destructive-quiet" onClick={() => setConfirming(true)}>
              Remove
            </Button>
          </div>
        )}
      </div>
      {pending && (
        <div class="row-extra">
          <PendingNote />
        </div>
      )}
      {confirming && !pending && (
        <div class="row-extra">
          <InlineConfirm
            destructive
            message={`Remove ${rpc.label}?`}
            detail="Its address is deleted from Keychain. Balance reads stop until another network is active."
            confirmLabel="Remove"
            onCancel={() => setConfirming(false)}
            onConfirm={() => void remove()}
          />
        </div>
      )}
    </div>
  );
}
