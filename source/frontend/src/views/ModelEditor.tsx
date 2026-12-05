import { useEffect, useRef, useState } from "preact/hooks";
import {
  desktopAPI,
  type AuthKind,
  type CaptureSecretResponse,
  type FoundModelServer,
  type ModelConnectionView,
  type ModelDraftRequest,
  type Preset,
  type ProbeModelDraftResponse,
  type TestModelDraftResponse,
} from "../bridge/api";
import { useStore } from "../lib/store";
import { countdown, hostOf, presetName } from "../lib/format";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { useNow } from "../lib/hooks";
import { refreshConversations, refreshSettings, store } from "../state/app";
import { Badge, Checkbox, CommandLine, CommandSnippet, CopyButton, HelpToggle, useFieldId, useInfo, TextField, Toggle } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { fieldInfo } from "./fieldInfo";
import { Banner, PendingNote, StatusLine } from "../ui/feedback";
import { IconCheck, IconKey, IconShield } from "../ui/icons";

type Busy = "probe" | "test" | "activate" | "key" | null;

// The Claude Code companion (cmd/claude-companion) listens on this fixed loopback
// address but relays to Anthropic, so it is shown and handled as hosted. Mirrors
// openai.ClaudeCodeCompanionHostPort in Go.
const CLAUDE_COMPANION_HOST = "127.0.0.1:42874";

function relaysToHosted(url: string): boolean {
  try {
    const u = new URL(url);
    return u.protocol === "http:" && u.host === CLAUDE_COMPANION_HOST;
  } catch {
    return false;
  }
}

// OpenRouter has two choices in the picker: an API key (Hosted) and a browser sign-in
// (Subscriptions). Both save a connection with the openrouter preset.
export const OPENROUTER_SIGN_IN = "openrouter-signin";

// presetForChoice returns the preset behind a picker choice, renamed for the sign-in choice.
export function presetForChoice(presets: Preset[], choice: string): Preset | undefined {
  if (choice !== OPENROUTER_SIGN_IN) {
    return presets.find((p) => p.id === choice);
  }
  const p = presets.find((x) => x.id === "openrouter");
  return p && { ...p, id: OPENROUTER_SIGN_IN };
}

function isLoopback(url: string): boolean {
  try {
    const u = new URL(url);
    return u.protocol === "http:" && (u.hostname === "127.0.0.1" || u.hostname === "[::1]");
  } catch {
    return false;
  }
}

export function StreamingPrivacyNote() {
  return (
    <div class="privacy-note" role="note">
      <IconShield size={13} />
      <p>{STREAMING_PRIVACY_NOTE}</p>
    </div>
  );
}

type SignInProvider = "openrouter" | "chatgpt";

// Browser sign-in flows. Go keeps the resulting key or tokens; the page only ever
// receives a secret draft ID.
const SIGN_IN: Record<SignInProvider, {
  label: string;
  start: () => Promise<{ state: string; authorizeUrl?: string }>;
  poll: (state: string) => Promise<CaptureSecretResponse>;
  cancel: (state: string) => Promise<unknown>;
}> = {
  openrouter: {
    label: "OpenRouter",
    start: () => desktopAPI.startOpenRouterOAuth(),
    poll: (state) => desktopAPI.pollOpenRouterOAuth({ state }),
    cancel: (state) => desktopAPI.cancelOpenRouterOAuth({ state }),
  },
  chatgpt: {
    label: "ChatGPT",
    start: () => desktopAPI.startChatGPTSignIn(),
    poll: (state) => desktopAPI.pollChatGPTSignIn({ state }),
    cancel: (state) => desktopAPI.cancelChatGPTSignIn({ state }),
  },
};

// A choice with a sign-in provider signs in only; every other choice takes an API key.
function signInProviderFor(choice: string): SignInProvider | null {
  return choice === OPENROUTER_SIGN_IN ? "openrouter" : choice === "chatgpt" ? "chatgpt" : null;
}

export const STREAMING_PRIVACY_NOTE =
  "Streaming sends the reply as many small encrypted packets. Their sizes and timing can reveal information about the reply to anyone who can observe the network path. With streaming off, the reply arrives in one response.";


export function ModelEditor({
  onActivated,
  onCancel,
  submitLabel = "Activate",
  initialPresetId = "llama-server",
  hideProviders = false,
  formId,
  onReadyChange,
}: {
  onActivated: (conn: ModelConnectionView) => void;
  onCancel?: () => void;
  submitLabel?: string;
  initialPresetId?: string;
  hideProviders?: boolean;
  formId?: string;
  onReadyChange?: (ready: boolean) => void;
}) {
  const settings = useStore(store, (s) => s.settings);
  const presets = settings?.presets ?? [];
  const hasExisting = (settings?.models.length ?? 0) > 0;

  const listId = useFieldId("models");
  const [choice, setChoice] = useState(initialPresetId);
  const presetId = choice === OPENROUTER_SIGN_IN ? "openrouter" : choice;
  const preset: Preset | undefined = presets.find((p) => p.id === presetId);
  const [baseUrl, setBaseUrl] = useState(preset?.defaultBaseUrl ?? "http://127.0.0.1:8080/v1");
  const [keySecret, setKeySecret] = useState<CaptureSecretResponse | null>(null);
  const [modelId, setModelId] = useState(preset?.defaultModelId ?? "");
  const [label, setLabel] = useState("");
  const [streamOverride, setStreamOverride] = useState<boolean | null>(null);
  const [forwards, setForwards] = useState(false);
  const [probe, setProbe] = useState<ProbeModelDraftResponse | null>(null);
  const [test, setTest] = useState<TestModelDraftResponse | null>(null);
  const [busy, setBusy] = useState<Busy>(null);
  const [oauthState, setOauthState] = useState<string | null>(null);
  // The sign-in page Go opened, so the person can open it in another browser or profile.
  const [oauthURL, setOauthURL] = useState<string | null>(null);
  const signInProvider = signInProviderFor(choice);
  const oauthTimerRef = useRef<number | null>(null);
  const oauthStateRef = useRef<string | null>(null);
  const oauthProviderRef = useRef<SignInProvider>("openrouter");
  const [error, setError] = useState<{ step: Busy; copy: ErrorCopy } | null>(null);
  const [note, setNote] = useState<string | null>(null);
  // Model servers already running on this Mac (design 9.1), and the models of the one picked here.
  const [found, setFound] = useState<FoundModelServer[]>([]);
  const [foundModels, setFoundModels] = useState<string[]>([]);
  const providerInfo = useInfo("Provider", fieldInfo.modelProvider);

  // Discovery only offers servers. A failed look leaves the editor as it was.
  useEffect(() => {
    let alive = true;
    desktopAPI
      .discoverLocalModels()
      .then((r) => {
        if (alive) {
          setFound(r.servers);
        }
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, []);
  const keyInfo = useInfo("API key", fieldInfo.modelApiKey);

  const fixedUrl = !!preset && !preset.isLocal;
  const authKind: AuthKind = preset?.defaultAuthRequired ? "api_key" : "none";
  const effectiveUrl = fixedUrl ? preset?.defaultBaseUrl ?? "" : baseUrl.trim();
  const loopback = isLoopback(effectiveUrl);
  // The Claude Code companion is loopback but forwards to Anthropic, like a marked gateway.
  const local = loopback && !forwards && !relaysToHosted(effectiveUrl);
  const hosted = !local;
  const origin = effectiveUrl ? safeOrigin(effectiveUrl) : "";
  const streamEnabled = streamOverride ?? local;
  const needsConfirm = hosted || authKind === "api_key" || hasExisting;
  const now = useNow(!!test || !!keySecret);
  const testExpired = !!test && test.expiresAtMs <= now;
  const keyExpired = !!keySecret?.expiresAtMs && keySecret.expiresAtMs <= now;

  const subscriptionIds = ["chatgpt", "claude-code", OPENROUTER_SIGN_IN];
  const localPresets = presets.filter((p) => p.isLocal);
  const hostedPresets = presets.filter((p) => !p.isLocal && !subscriptionIds.includes(p.id));
  const subscriptionPresets = subscriptionIds.flatMap((id) => presetForChoice(presets, id) ?? []);

  function resetVerification(alsoProbe: boolean): void {
    setTest(null);
    if (alsoProbe) {
      setProbe(null);
    }
    setError(null);
    setNote(null);
  }

  function choosePreset(id: string): void {
    const p = presetForChoice(presets, id);
    cancelOAuthFlow();
    if (busy === "key") {
      setBusy(null);
    }
    setChoice(id);
    setBaseUrl(p?.defaultBaseUrl ?? "");
    setModelId(p?.defaultModelId ?? "");
    setKeySecret(null);
    setStreamOverride(null);
    setForwards(false);
    setFoundModels([]);
    resetVerification(true);
  }

  // A found server fills the editor like its preset, at the address where it answered. The
  // forwarding question still applies, because the server can pass messages on.
  function pickFound(server: FoundModelServer): void {
    choosePreset(server.presetId);
    setBaseUrl(server.baseUrl);
    setFoundModels(server.models);
    if (server.models.length === 1 && server.models[0]) {
      setModelId(server.models[0]);
    }
  }

  function draft(): ModelDraftRequest {
    const req: ModelDraftRequest = { preset: presetId, authKind };
    if (loopback && forwards) {
      req.forwardsRemote = true;
    }
    if (effectiveUrl) {
      req.baseUrl = effectiveUrl;
    }
    if (authKind === "api_key" && keySecret?.secretDraftId) {
      req.apiKeySecretDraftId = keySecret.secretDraftId;
    }
    if (modelId.trim()) {
      req.modelId = modelId.trim();
    }
    const id = test?.draftId ?? probe?.draftId;
    if (id) {
      req.draftId = id;
    }
    return req;
  }

  useEffect(() => {
    return () => {
      if (oauthTimerRef.current !== null) {
        window.clearInterval(oauthTimerRef.current);
      }
      // Tell Go to forget the flow so a late browser callback mints no orphaned key.
      const state = oauthStateRef.current;
      if (state) {
        void SIGN_IN[oauthProviderRef.current].cancel(state).catch(() => undefined);
      }
    };
  }, []);

  function stopOAuthPoll(): void {
    if (oauthTimerRef.current !== null) {
      window.clearInterval(oauthTimerRef.current);
      oauthTimerRef.current = null;
    }
    oauthStateRef.current = null;
    setOauthState(null);
    setOauthURL(null);
  }

  // cancelOAuthFlow stops polling and also cancels the flow in Go. Use it when the user
  // abandons sign-in; use stopOAuthPoll alone once Go has already finished the flow.
  function cancelOAuthFlow(): void {
    const state = oauthStateRef.current;
    const provider = oauthProviderRef.current;
    stopOAuthPoll();
    if (state) {
      void SIGN_IN[provider].cancel(state).catch(() => undefined);
    }
  }

  async function signIn(provider: SignInProvider): Promise<void> {
    cancelOAuthFlow();
    oauthProviderRef.current = provider;
    const flow = SIGN_IN[provider];
    setBusy("key");
    setError(null);
    setNote(null);
    try {
      const start = await flow.start();
      oauthStateRef.current = start.state;
      setOauthState(start.state);
      setOauthURL(start.authorizeUrl ?? null);
      setNote("Complete sign-in in your browser; Access Layer will receive the credentials directly.");
      oauthTimerRef.current = window.setInterval(() => {
        void (async () => {
          try {
            const res = await flow.poll(start.state);
            if (res.confirmed) {
              stopOAuthPoll();
              setKeySecret(res);
              setBusy(null);
              resetVerification(true);
            }
          } catch (err) {
            stopOAuthPoll();
            setBusy(null);
            setError({ step: "key", copy: describeThrown(err) });
          }
        })();
      }, 1000);
    } catch (err) {
      setBusy(null);
      setError({ step: "key", copy: describeThrown(err) });
    }
  }

  async function capture(kind: "model_api_key"): Promise<void> {
    setBusy("key");
    setError(null);
    try {
      const res = await desktopAPI.captureSecret({ kind });
      if (!res.confirmed) {
        setNote("Nothing was captured. The secure prompt was canceled.");
        return;
      }
      setKeySecret(res);
      resetVerification(true);
    } catch (err) {
      setError({ step: "key", copy: describeThrown(err) });
    } finally {
      setBusy(null);
    }
  }

  async function runProbe(): Promise<void> {
    setBusy("probe");
    setError(null);
    setNote(null);
    try {
      const res = await desktopAPI.probeModelDraft(draft());
      setProbe(res);
      // Fill the field only when the server offers exactly one model (a local server); with
      // many, any pick would be a guess.
      const found = res.discoveredModels ?? [];
      if (!modelId.trim() && found.length === 1 && found[0]) {
        setModelId(found[0]);
      }
    } catch (err) {
      setProbe(null);
      if (errorCode(err) === "canceled") {
        setNote("Check canceled. Nothing was sent.");
      } else {
        setError({ step: "probe", copy: describeThrown(err, { origin, hosted }) });
      }
    } finally {
      setBusy(null);
    }
  }

  async function runTest(): Promise<void> {
    setBusy("test");
    setError(null);
    setNote(null);
    try {
      setTest(await desktopAPI.testModelDraft(draft()));
    } catch (err) {
      setTest(null);
      if (errorCode(err) === "canceled") {
        setNote("Test canceled. Nothing was sent.");
      } else {
        setError({ step: "test", copy: describeThrown(err, { origin, hosted }) });
      }
    } finally {
      setBusy(null);
    }
  }

  async function activate(): Promise<void> {
    if (!test) {
      return;
    }
    setBusy("activate");
    setError(null);
    setNote(null);
    try {
      const req: ModelDraftRequest = { ...draft(), draftId: test.draftId, revision: test.revision };
      if (label.trim()) {
        req.label = label.trim();
      }
      if (streamOverride !== null) {
        req.streamEnabled = streamOverride;
      }
      const res = await desktopAPI.activateModel(req);
      if (!res.activated || !res.connection) {
        setNote("Activation canceled in the system dialog. Nothing was saved.");
        return;
      }
      await refreshSettings();
      void refreshConversations();
      onActivated(res.connection);
    } catch (err) {
      setError({ step: "activate", copy: describeThrown(err, { origin, hosted }) });
      if (errorCode(err).startsWith("keychain_")) {
        void refreshSettings();
      }
    } finally {
      setBusy(null);
    }
  }

  const discovered = probe?.discoveredModels ?? foundModels;
  const hasValidUrl = !!effectiveUrl;
  const canProbe =
    !busy && hasValidUrl && (authKind === "none" || (!!keySecret && !keyExpired));
  const canTest = canProbe && modelId.trim().length > 0;
  const canActivate = canProbe && !!test && !testExpired;
  useEffect(() => { onReadyChange?.(canActivate); }, [canActivate, onReadyChange]);
  // Choosing a model sends the test prompt by itself, once per destination, key and model.
  // The pause lets typing finish first; a failed or canceled test waits for "Try again".
  const testKey = canTest
    ? [presetId, effectiveUrl, keySecret?.secretDraftId ?? "", forwards, modelId.trim()].join("|")
    : "";
  const testedKeyRef = useRef("");
  useEffect(() => {
    if (!testKey || test || testedKeyRef.current === testKey) {
      return;
    }
    const timer = window.setTimeout(() => {
      testedKeyRef.current = testKey;
      void runTest();
    }, 700);
    return () => window.clearTimeout(timer);
  }, [testKey, test]);
  const canRetest = canTest && testedKeyRef.current === testKey && (!test || testExpired);
  const EditorTag = formId ? "form" : "div";
  const pendingCopy = needsConfirm
    ? "Waiting for confirmation in the system dialog"
    : `Contacting ${hostOf(origin)}`;

  const presetOptions = (p: Preset) => (
      <label key={p.id} class={`preset-card${p.id === choice ? " is-selected" : ""}`}>
        <input
          type="radio"
          name="model-preset"
          class="visually-hidden"
          value={p.id}
          checked={p.id === choice}
          onChange={() => choosePreset(p.id)}
        />
        <span class="preset-name">{presetName(p)}</span>
        <span class="preset-sub">
          {p.id === OPENROUTER_SIGN_IN ? "Sign in, no key" : p.defaultBaseUrl ? hostOf(p.defaultBaseUrl) : "OpenAI-compatible"}
        </span>
      </label>
  );

  return (
    <EditorTag class="editor" id={formId} onSubmit={(e) => { e.preventDefault(); if (canActivate) void activate(); }}>
      {!hideProviders && found.length > 0 && (
        <section class="editor-section" aria-labelledby="ed-found">
          <h3 class="editor-heading" id="ed-found">
            On this Mac
          </h3>
          <div class="card" role="list" aria-label="Model servers on this Mac">
            {found.map((server) => (
              <div class="row" role="listitem" key={server.baseUrl}>
                <div class="row-main">
                  <div class="row-text">
                    <p class="row-title">Found {server.name} on this Mac</p>
                    <p class="field-help">
                      <span class="mono">{hostOf(server.baseUrl)}</span>
                      {" · "}
                      {server.models.length === 0
                        ? "No models listed"
                        : server.models.slice(0, 3).join(", ") +
                          (server.models.length > 3 ? ` and ${server.models.length - 3} more` : "")}
                    </p>
                  </div>
                  <div class="row-actions">
                    <Button size="sm" aria-label={`Use ${server.name}`} onClick={() => pickFound(server)}>
                      Use
                    </Button>
                  </div>
                </div>
              </div>
            ))}
          </div>
        </section>
      )}
      {!hideProviders && <fieldset class="editor-section">
        <legend class="editor-heading">Provider {providerInfo.button}</legend>
        {providerInfo.panel}
        <div class="preset-groups">
          <div class="preset-group">
            <p class="preset-group-label">On this Mac</p>
            <div class="preset-grid">{localPresets.map(presetOptions)}</div>
          </div>
          <div class="preset-group">
            <p class="preset-group-label">Hosted, with an API key</p>
            <div class="preset-grid">{hostedPresets.map(presetOptions)}</div>
          </div>
          <div class="preset-group">
            <p class="preset-group-label">Subscriptions</p>
            <div class="preset-grid">{subscriptionPresets.map(presetOptions)}</div>
          </div>
        </div>
      </fieldset>}

      <section class="editor-section" aria-labelledby="ed-endpoint">
        <h3 class="editor-heading" id="ed-endpoint">
          Endpoint
          {origin && (
            <Badge tone={hosted ? "hosted" : "local"}>
              {hosted ? "Hosted" : "Local"}
            </Badge>
          )}
        </h3>
        {fixedUrl ? (
          <div class="readonly-value">
            <span class="mono">{preset?.defaultBaseUrl}</span>
            <span class="field-help">Set by the {presetName(preset)} preset.</span>
          </div>
        ) : (
          <>
            <TextField
              label="Base URL"
              info={fieldInfo.modelBaseUrl}
              mono
              value={baseUrl}
              placeholder="http://127.0.0.1:8080/v1"
              onInput={(v) => {
                setBaseUrl(v);
                setFoundModels([]);
                resetVerification(true);
              }}
              help="Change the port if your server listens elsewhere."
            />
            {presetId === "llama-server" && (
              <HelpToggle label="How to start llama-server" hint="Two Terminal commands">
                <CommandSnippet
                  step={1}
                  label="Install llama.cpp"
                  description="Skip this if llama-server is already installed."
                  command="brew install llama.cpp"
                />
                <CommandSnippet
                  step={2}
                  label="Start a model"
                  description="Downloads the recommended Qwen3-4B model (2.5 GB) and serves it on 127.0.0.1:8080. Keep the Terminal window open."
                  command={"llama-server \\\n  -hf unsloth/Qwen3-4B-Instruct-2507-GGUF \\\n  --host 127.0.0.1 --port 8080"}
                >
                  <CommandLine
                    label="Or use a GGUF file you already have (change the path):"
                    command={"llama-server \\\n  --model ~/models/model.gguf \\\n  --host 127.0.0.1 --port 8080"}
                  />
                </CommandSnippet>
                <CommandSnippet step={3} label="Come back here" description="Press Check connection below. The model fills in by itself." />
              </HelpToggle>
            )}
            {presetId === "ollama" && (
              <HelpToggle label="How to start Ollama" hint="Three Terminal commands">
                <CommandSnippet step={1} label="Install Ollama" description="Skip this if Ollama is already installed." command="brew install ollama" />
                <CommandSnippet
                  step={2}
                  label="Start Ollama"
                  description="Runs Ollama on 127.0.0.1:11434 now and at every login. Skip this if the Ollama app is open."
                  command="brew services start ollama"
                />
                <CommandSnippet step={3} label="Download a model" description="About 2.5 GB, once." command="ollama pull qwen3:4b" />
                <CommandSnippet step={4} label="Come back here" description="Press Check connection below, then pick the model." />
              </HelpToggle>
            )}
          </>
        )}
        {loopback && (
          <Checkbox
            label="Forwards to a remote provider"
            checked={forwards}
            onChange={(v) => {
              setForwards(v);
              setStreamOverride(null);
              resetVerification(false);
            }}
            description="Turn this on if this local server passes your messages on to a model elsewhere, such as a gateway. The app then protects them as it does for a hosted model."
          />
        )}
      </section>

      {authKind === "api_key" && (
        <section class="editor-section" aria-labelledby="ed-auth">
          <h3 class="editor-heading" id="ed-auth">
            {signInProvider ? "Account" : <>API key {keyInfo.button}</>}
          </h3>
          {!signInProvider && keyInfo.panel}
          <div class="secret-row">
            <IconKey size={14} />
            <div class="secret-text">
              {keySecret && !keyExpired ? (
                <>
                  <span class="secret-title">
                    Key captured
                    <IconCheck size={12} />
                  </span>
                  <span class="field-help">
                    Held in memory for {countdown(keySecret.expiresAtMs ?? now, now)}. Saved to Keychain only when you activate.
                  </span>
                </>
              ) : (
                <>
                  <span class="secret-title">
                    {signInProvider
                      ? keyExpired ? "Sign-in expired" : "Not signed in"
                      : keyExpired ? "Captured key expired" : "No key yet"}
                  </span>
                  <span class="field-help">
                    {signInProvider
                      ? `You sign in on ${SIGN_IN[signInProvider].label}'s page in your browser. This window never receives your credentials.`
                      : "You type the key into a macOS secure prompt. This window never receives it."}
                  </span>
                </>
              )}
            </div>
            <div class="secret-actions">
              {!signInProvider ? (
                <Button size="sm" variant={keySecret ? "secondary" : "primary"} busy={busy === "key"} onClick={() => void capture("model_api_key")}>
                  {keySecret ? "Replace key" : "Enter API key"}
                </Button>
              ) : oauthState ? (
                <Button size="sm" variant="quiet" onClick={() => { cancelOAuthFlow(); setBusy(null); setNote(`${SIGN_IN[signInProvider].label} sign-in canceled.`); }}>
                  Cancel sign-in
                </Button>
              ) : (
                <Button size="sm" variant={keySecret ? "secondary" : "primary"} disabled={!!busy} onClick={() => void signIn(signInProvider)}>
                  {keySecret ? "Sign in again" : `Sign in with ${SIGN_IN[signInProvider].label}`}
                </Button>
              )}
            </div>
          </div>
          {busy === "key" && (
            <PendingNote>
              {oauthState ? `Waiting for ${SIGN_IN[oauthProviderRef.current].label} sign-in in your browser` : "Waiting for the secure prompt"}
            </PendingNote>
          )}
          {oauthState && oauthURL && (
            <div class="probe-row">
              <span class="field-help">
                Wrong browser or account? Copy the sign-in link and open it in the browser or profile you want, on this
                Mac. The link works once and expires with this attempt.
              </span>
              <CopyButton text={oauthURL} label="Copy sign-in link" />
            </div>
          )}
          {error?.step === "key" && <StepError copy={error.copy} />}
          {presetId === "claude-code" && (
            <HelpToggle label="How to start the Claude Code companion" hint="Messages are tied to your Claude account">
              <CommandSnippet
                step={1}
                label="Sign in to Claude Code once"
                description="Install Claude Code, run it, and follow its sign-in. Then quit it."
                command="claude"
              />
              <CommandSnippet
                step={2}
                label="Start the companion from the source folder"
                description="Through Tor, so Anthropic does not see your IP address. It runs Claude Code with its tools, hooks, MCP servers and telemetry off."
                command={"go run ./cmd/claude-companion \\\n  -https-proxy http://127.0.0.1:9080"}
              >
                <CommandLine label="Or connect directly (Anthropic sees your IP address):" command="go run ./cmd/claude-companion" />
              </CommandSnippet>
              <CommandSnippet step={3} label="Paste the key it prints" description="Press Enter API key above and paste it." />
            </HelpToggle>
          )}
          {authKind === "api_key" && (
            <p class="field-help">
              {!signInProvider && presetId !== "claude-code" && "Tip: Prefer a project-scoped API key with a monthly spend cap. "}
              {presetId === "anthropic" && "Create an x-api-key in the Anthropic Console."}
              {presetId === "gemini" && "Create a Gemini API key at aistudio.google.com/apikey."}
              {presetId === "github-models" && "Use a fine-grained GitHub PAT with the models:read permission."}
              {presetId === "huggingface" && "Use a Hugging Face token with Inference Providers access."}
              {presetId === "openrouter" &&
                (signInProvider
                  ? "Signing in creates an OpenRouter key for this app. Its credit limit is set in your OpenRouter settings."
                  : "OpenRouter keys are credit-capped in your OpenRouter settings.")}
              {presetId === "chatgpt" &&
                "Uses your ChatGPT plan instead of an API key. Requests count against your plan's limits and are tied to your ChatGPT account. Run Check connection after signing in to list the models your plan allows."}
              {presetId === "claude-code" &&
                "Paste the companion key that the helper script prints, not an Anthropic API key. Claude Code itself stays signed in with your own Claude account."}
            </p>
          )}
        </section>
      )}

      <section class="editor-section" aria-labelledby="ed-verify">
        <h3 class="editor-heading" id="ed-verify">
          Model
        </h3>
        <div class="probe-row">
          <Button size="sm" disabled={!canProbe} busy={busy === "probe"} onClick={() => void runProbe()}>
            Check connection
          </Button>
          {busy === "probe" ? (
            <PendingNote>{pendingCopy}</PendingNote>
          ) : probe ? (
            <StatusLine tone={probe.ok ? "ok" : "warn"}>
              {probe.safeStatus || (probe.ok ? "Server reachable" : "Not verified")}
              {discovered.length > 0 &&
                ` · ${probe.discoveredModelsTruncated ? "more than " : ""}${discovered.length} ${
                  discovered.length === 1 ? "model" : "models"
                } available`}
            </StatusLine>
          ) : (
            <p class="field-help">Lists the models the server offers.</p>
          )}
        </div>
        {error?.step === "probe" && <StepError copy={error.copy} />}
        {/* A text field with the discovered IDs as suggestions: providers list hundreds of models,
            and the preset's default stays in place instead of an arbitrary first entry. */}
        <TextField
          label="Model ID"
          info={fieldInfo.modelId}
          mono
          value={modelId}
          placeholder={preset?.isLocal || presetId === "chatgpt" ? "Run Check connection to fill this in" : "provider/model-name"}
          {...(discovered.length > 0 ? { list: listId } : {})}
          {...(discovered.length > 1 ? { help: "Suggestions come from the models the server offers." } : {})}
          onInput={(v) => {
            setModelId(v);
            resetVerification(false);
          }}
        />
        {discovered.length > 0 && (
          <datalist id={listId}>
            {discovered.map((m) => (
              <option key={m} value={m} />
            ))}
          </datalist>
        )}
        <TextField
          label="Name"
          value={label}
          placeholder={presetName(preset)}
          info={fieldInfo.connectionName}
          maxLength={80}
          onInput={setLabel}
          help="Shown in the model picker and Settings."
        />
        {/* A local server always streams; the choice matters only for a hosted one. */}
        {hosted && (
          <Toggle
            label="Show replies as they are written"
            info={fieldInfo.streaming}
            checked={streamEnabled}
            onChange={(v) => setStreamOverride(v)}
            description={
              streamEnabled ? "On for a hosted endpoint." : "Off by default for hosted endpoints. Replies arrive in one response."
            }
          />
        )}
        {hosted && streamEnabled && <StreamingPrivacyNote />}
        <div class="verify-row">
          {canRetest && (
            <Button onClick={() => void runTest()}>
              Try again
            </Button>
          )}
          {!formId && <Button variant="primary" disabled={!canActivate} busy={busy === "activate"} onClick={() => void activate()}>
            {submitLabel}
          </Button>}
          {onCancel && (
            <Button variant="quiet" onClick={onCancel} disabled={busy === "activate"}>
              Cancel
            </Button>
          )}
        </div>
        {busy === "test" && <PendingNote>{pendingCopy}</PendingNote>}
        {busy === "activate" && <PendingNote />}
        {!busy && test && !testExpired && (
          <StatusLine tone="ok">
            {test.safeStatus} for <span class="mono">{test.modelId}</span>. Activate within{" "}
            {countdown(test.expiresAtMs, now)}.
          </StatusLine>
        )}
        {!busy && testExpired && (
          <StatusLine tone="warn">The verification expired. Press Try again.</StatusLine>
        )}
        {!busy && !test && !error && (
          <p class="field-help">
            {canTest ? "Testing the model" : "Choose a model and the app tests it"}: it sends “Reply with OK.” to{" "}
            {origin ? hostOf(origin) : "the endpoint"}.
            {needsConfirm ? " macOS asks you to approve it first." : ""}
          </p>
        )}
        {error && error.step !== "probe" && error.step !== "key" && <StepError copy={error.copy} />}
        {note && (
          <p class="field-help" role="status">
            {note}
          </p>
        )}
      </section>
    </EditorTag>
  );
}

function StepError({ copy }: { copy: ErrorCopy }) {
  return (
    <Banner tone="error" title={copy.title} live>
      {copy.detail}
    </Banner>
  );
}

function safeOrigin(url: string): string {
  try {
    return new URL(url).origin;
  } catch {
    return url;
  }
}
