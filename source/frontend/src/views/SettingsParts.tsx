import { useEffect, useState } from "preact/hooks";
import {
  desktopAPI,
  type BrowserInfo,
  type CaptureSecretResponse,
  type RPCProfileView,
  type TestRPCDraftResponse,
} from "../bridge/api";
import { useStore } from "../lib/store";
import { ANVIL, SEPOLIA, countdown, isL2Chain, supportedChains } from "../lib/format";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { useNow } from "../lib/hooks";
import { refreshSettings, store, toast } from "../state/app";
import { Badge, SelectField, Skeleton, TextField } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { fieldInfo } from "./fieldInfo";
import { Banner, PendingNote, StatusLine } from "../ui/feedback";
import { IconCheck, IconLock, IconRefresh } from "../ui/icons";

// --- RPC profile editor ---

// A preset passes fixedChainId, and the editor then offers no network to pick.
export function RpcEditor({
  onActivated,
  onCancel,
  fixedChainId,
}: {
  onActivated: (profile: RPCProfileView) => void;
  onCancel?: () => void;
  fixedChainId?: number;
}) {
  const [chainId, setChainId] = useState<number>(fixedChainId ?? SEPOLIA);
  const [label, setLabel] = useState("");
  const [secret, setSecret] = useState<CaptureSecretResponse | null>(null);
  const [test, setTest] = useState<TestRPCDraftResponse | null>(null);
  const [busy, setBusy] = useState<"capture" | "test" | "activate" | null>(null);
  const [error, setError] = useState<ErrorCopy | null>(null);
  const [note, setNote] = useState<string | null>(null);
  const now = useNow(!!secret || !!test);
  const secretExpired = !!secret?.expiresAtMs && secret.expiresAtMs <= now;
  const testExpired = !!test && test.expiresAtMs <= now;

  function reset(): void {
    setTest(null);
    setError(null);
    setNote(null);
  }

  async function capture(): Promise<void> {
    setBusy("capture");
    reset();
    let captured: CaptureSecretResponse | null = null;
    try {
      const res = await desktopAPI.captureSecret({ kind: "rpc_url" });
      if (res.confirmed) {
        setSecret(res);
        captured = res;
      } else {
        setNote("Nothing was captured. The secure prompt was canceled.");
      }
    } catch (err) {
      setError(describeThrown(err));
      if (errorCode(err).startsWith("keychain_")) {
        void refreshSettings();
      }
    } finally {
      setBusy(null);
    }
    // A new address is tested at once, as a new model is.
    if (captured) {
      await runTest(captured);
    }
  }

  async function runTest(draft = secret, chain = chainId): Promise<void> {
    if (!draft?.secretDraftId) {
      return;
    }
    setBusy("test");
    reset();
    try {
      setTest(
        await desktopAPI.testRPCDraft({ chainId: chain, rpcUrlSecretDraftId: draft.secretDraftId })
      );
    } catch (err) {
      if (errorCode(err) === "canceled") {
        setNote("Test canceled. Nothing was sent.");
      } else {
        setError(describeThrown(err, { kind: "rpc", origin: draft.safeOrigin ?? "" }));
        if (errorCode(err).startsWith("keychain_")) {
          void refreshSettings();
        }
      }
    } finally {
      setBusy(null);
    }
  }

  async function activate(): Promise<void> {
    if (!test || !secret?.secretDraftId) {
      return;
    }
    setBusy("activate");
    setError(null);
    try {
      const req = {
        draftId: test.draftId,
        revision: test.revision,
        chainId,
        rpcUrlSecretDraftId: secret.secretDraftId,
        ...(label.trim() ? { label: label.trim() } : {}),
        // An L2 profile is saved without becoming the active network; "Make active" signs there.
        ...(isL2Chain(chainId) ? {} : { setActive: true }),
      };
      const res = await desktopAPI.activateRPC(req);
      if (!res.activated || !res.profile) {
        setNote("Activation canceled in the system dialog. Nothing was saved.");
        return;
      }
      await refreshSettings();
      onActivated(res.profile);
    } catch (err) {
      setError(describeThrown(err));
      if (errorCode(err).startsWith("keychain_")) {
        void refreshSettings();
      }
    } finally {
      setBusy(null);
    }
  }

  return (
    <div class="editor">
      <section class="editor-section" aria-label="Network">
        {fixedChainId === undefined && (
          <SelectField
            label="Network to use"
            info={fieldInfo.rpcNetwork}
            value={String(chainId)}
            options={supportedChains.map((c) => ({ value: String(c.id), label: c.id === ANVIL ? "Local test network (this Mac)" : c.name }))}
            onChange={(v) => {
              setChainId(Number(v));
              reset();
              // The same address is tested again against the network just picked.
              if (secret && !secretExpired && !busy) {
                void runTest(secret, Number(v));
              }
            }}
            help={
              isL2Chain(chainId)
                ? "A faster test network built on Ethereum. It is saved for moving funds; make it active later to pay on it."
                : chainId === ANVIL
                  ? "The test network on this Mac. Use the same address in your wallet."
                  : "Ethereum's free test network. Networks with real money are not allowed."
            }
          />
        )}
        <TextField
          label="Name"
          info={fieldInfo.rpcName}
          value={label}
          maxLength={80}
          placeholder={chainId === ANVIL ? "Local test network" : "My network"}
          onInput={setLabel}
        />
        <div class="secret-row">
          <IconLock size={14} />
          <div class="secret-text">
            {secret && !secretExpired ? (
              <>
                <span class="secret-title">
                  Address entered <IconCheck size={12} />
                </span>
                <span class="field-help">
                  <span class="mono">{secret.safeOrigin}</span>. Test it within {countdown(secret.expiresAtMs ?? now, now)}.
                </span>
              </>
            ) : (
              <>
                <span class="secret-title">{secretExpired ? "The address expired" : "No network address yet"}</span>
                <span class="field-help">
                  It may contain an access key, so you type it in a secure macOS window. Only its start is shown here.
                </span>
              </>
            )}
          </div>
          <div class="secret-actions">
            <Button size="sm" variant={secret ? "secondary" : "primary"} busy={busy === "capture"} onClick={() => void capture()}>
              {secret ? "Replace address" : "Enter address"}
            </Button>
          </div>
        </div>
        {busy === "capture" && <PendingNote>Waiting for the secure prompt</PendingNote>}
      </section>

      <section class="editor-section" aria-label="Verify">
        <div class="verify-row">
          <Button disabled={!secret || secretExpired || !!busy} busy={busy === "test"} onClick={() => void runTest()}>
            Test connection
          </Button>
          <Button
            variant="primary"
            disabled={!secret || secretExpired || !test || testExpired || !!busy}
            busy={busy === "activate"}
            onClick={() => void activate()}
          >
            {isL2Chain(chainId) ? "Save" : "Activate"}
          </Button>
          {onCancel && (
            <Button variant="quiet" onClick={onCancel}>
              Cancel
            </Button>
          )}
        </div>
        {(busy === "test" || busy === "activate") && <PendingNote />}
        {test && !testExpired && !busy && (
          <StatusLine tone="ok">
            {test.chainName} verified at block <span class="mono">{test.probe.blockNumber.toLocaleString()}</span>
            {test.probe.lightClientFallback ? " (Helios light-client fallback)" : ""}. Activate within{" "}
            {countdown(test.expiresAtMs, now)}.
          </StatusLine>
        )}
        {error && (
          <Banner tone="error" title={error.title} live>
            {error.detail}
          </Banner>
        )}
        {note && (
          <p class="field-help" role="status">
            {note}
          </p>
        )}
      </section>
    </div>
  );
}

// --- Wallet browser picker ---

export interface BrowserOption {
  id: string;
  name: string;
  meta?: string;
}

// The installed browsers for the wallet bridge, "Automatic" first, and the saved choice.
export function useWalletBrowsers() {
  const selected = useStore(store, (s) => s.settings?.walletBrowserBundleId ?? "");
  const [browsers, setBrowsers] = useState<BrowserInfo[] | null>(null);
  const [error, setError] = useState<ErrorCopy | null>(null);
  const [saving, setSaving] = useState<string | null>(null);

  useEffect(() => {
    desktopAPI
      .listBrowsers()
      .then((r) => setBrowsers(r.browsers))
      .catch((err: unknown) => setError(describeThrown(err)));
  }, []);

  async function choose(bundleId: string): Promise<void> {
    setSaving(bundleId);
    try {
      await desktopAPI.setWalletBrowser({ bundleId });
      await refreshSettings();
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setSaving(null);
    }
  }

  const options: BrowserOption[] | null = browsers && [
    {
      id: "",
      name: "Automatic",
      meta: browsers[0] ? `Uses ${browsers[0].displayName}` : "No browser detected",
    },
    ...browsers.map((b) => ({ id: b.bundleId, name: b.displayName, ...(b.isDefault ? { meta: "System default" } : {}) })),
  ];
  return { selected, options, error, saving, choose };
}

export function BrowserPicker() {
  const { selected, options, error, saving, choose } = useWalletBrowsers();

  if (error) {
    return <Banner tone="error" title={error.title}>{error.detail}</Banner>;
  }
  if (!options) {
    return (
      <div class="radio-list" aria-busy="true">
        <Skeleton lines={3} />
      </div>
    );
  }
  return (
    <div class="radio-list" role="radiogroup" aria-label="Browser for the wallet bridge">
      {options.map((o) => (
        <label key={o.id || "auto"} class={`radio-row${selected === o.id ? " is-selected" : ""}`}>
          <input
            type="radio"
            name="wallet-browser"
            class="radio"
            checked={selected === o.id}
            disabled={!!saving}
            onChange={() => void choose(o.id)}
          />
          <span class="radio-name">{o.name}</span>
          {o.meta && <span class="radio-meta">{o.meta}</span>}
          {saving === o.id && <span class="radio-meta">Saving</span>}
        </label>
      ))}
    </div>
  );
}

// --- Keychain status ---

const keychainCopy: Record<string, { title: string; body: string }> = {
  ok: { title: "Available", body: "API keys and RPC URLs are stored in your login Keychain." },
  locked: {
    title: "Locked",
    body: "Saved API keys and RPC URLs cannot be read. Hosted models and RPC reads are paused until you unlock it.",
  },
  denied: {
    title: "Access declined",
    body: "macOS declined Keychain access for Access Layer. Retry and choose Allow when asked.",
  },
  unavailable: {
    title: "Unavailable",
    body: "The Keychain could not be reached. Local models without keys still work.",
  },
};

export function KeychainPanel() {
  const status = useStore(store, (s) => s.settings?.keychainStatus ?? "ok");
  const message = useStore(store, (s) => s.settings?.keychainMessage);
  const [busy, setBusy] = useState(false);
  const copy = keychainCopy[status] ?? keychainCopy.unavailable;

  async function retry(): Promise<void> {
    setBusy(true);
    try {
      const res = await desktopAPI.retryKeychainUnlock();
      await refreshSettings();
      toast(res.keychainStatus === "ok" ? "Keychain is available." : `Keychain is still ${res.keychainStatus}.`);
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div class="keychain-row">
      <span class={`status-dot is-${status}`} aria-hidden="true" />
      <div class="keychain-text">
        <p class="keychain-title">
          Keychain <Badge tone={status === "ok" ? "success" : "warning"}>{copy?.title}</Badge>
        </p>
        <p class="field-help">{copy?.body}</p>
        {message && status !== "ok" && <p class="field-help">{message}</p>}
      </div>
      {status !== "ok" && (
        <Button size="sm" icon={<IconRefresh size={13} />} busy={busy} onClick={() => void retry()}>
          Retry
        </Button>
      )}
    </div>
  );
}
