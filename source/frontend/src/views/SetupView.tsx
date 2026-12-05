import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type ModelConnectionView, type RPCProfileView } from "../bridge/api";
import { describeThrown, type ErrorCopy } from "../lib/errors";
import { useStore } from "../lib/store";
import { navigate, newConversation, store } from "../state/app";
import { Badge, CommandSnippet, CopyField, InfoTip, Toggle } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { Button } from "../verity/SettingsButton";
import { LogoMark } from "../verity/icons";
import { SetupProviders, setupProvider } from "./SetupProviders";
import { ModelEditor, presetForChoice } from "./ModelEditor";
import { NetworkPresets, type NetworkChoice } from "./NetworkPresets";
import { KeychainPanel } from "./SettingsParts";
import { stateText, stateTone, useStatus, type StatusState } from "./StatusPanel";

// Design 3.1 after the wallet connects (spec 5.9): the assistant, privacy only for a hosted model, and the network.
type StepId = "assistant" | "protect" | "network";

const stepInfo: Record<StepId, string> = {
  assistant: "Assistant",
  protect: "Privacy",
  network: "Network",
};

const SKIP_NETWORK = "Without a network, the assistant cannot read balances or make payments.";

// Opens the latest chat, or a new one, when setup ends.
async function finish(): Promise<void> {
  const convs = store.get().conversations;
  if (convs[0]) {
    navigate({ view: "agent", conversationId: convs[0].id });
  } else {
    navigate({ view: "agent", conversationId: null });
    await newConversation();
  }
}

// The first-run steps after the wallet connects, shown inside the gate's one card (AuthGate).
export function SetupSteps() {
  const settings = useStore(store, (s) => s.settings);
  const status = useStatus();
  const hasModel = (settings?.models.length ?? 0) > 0;
  // The connection that setup activated decides whether the privacy step is shown.
  const [chosen, setChosen] = useState<ModelConnectionView | null>(
    () => settings?.models.find((m) => m.isDefault) ?? settings?.models[0] ?? null
  );
  const steps: StepId[] = chosen?.isHosted ? ["assistant", "protect", "network"] : ["assistant", "network"];
  const [step, setStep] = useState<StepId>(hasModel ? (steps[1] ?? "network") : "assistant");
  const [network, setNetwork] = useState<{ profile: RPCProfileView; choice: NetworkChoice } | null>(null);
  const [providerId, setProviderId] = useState<string | null>(null);
  const [modelReady, setModelReady] = useState(false);
  const provider = providerId ? presetForChoice(settings?.presets ?? [], providerId) : undefined;
  const at = steps.indexOf(step);
  // Back from a chosen network shows the network list again before leaving the step.
  const back = () => (step === "network" && network ? setNetwork(null) : setStep(steps[at - 1] ?? "assistant"));
  const next = () => setStep(steps[at + 1] ?? "network");
  const providerTitle = provider ? setupProvider(provider) : null;
  const chooseProvider = (id: string | null) => { setModelReady(false); setProviderId(id); };

  return <>
    <header class="fr-top"><LogoMark /><span class="fr-wm">Verity</span><span class="fr-sep" /><b>Setup</b>
      <ol class="fr-steps" aria-label="Setup steps">{steps.map((id, i) => <li key={id} class={`fr-st${id === step ? " now" : i < at ? " done" : ""}`} aria-current={id === step ? "step" : undefined}><i aria-hidden="true" /><span class="step-title">{stepInfo[id]}</span></li>)}</ol>
    </header>
    <div class="fr-body" key={step}>
      {settings && settings.keychainStatus !== "ok" && <KeychainPanel />}
      {step === "assistant" && <>
        {providerTitle ? <>
          <button class="pback" type="button" onClick={() => chooseProvider(null)}>← All providers</button>
          <h2>{providerTitle[0]}</h2>
          <div class="setup-provider-detail"><ModelEditor key={providerId!} initialPresetId={providerId!} hideProviders formId="setup-model" onReadyChange={setModelReady} onActivated={(conn) => { setChosen(conn); setStep(conn.isHosted ? "protect" : "network"); }} /></div>
        </> : <>
          <h2>Choose your assistant</h2>
          {hasModel && <Banner tone="info" title="A model is already set up">Continue with {chosen?.label || chosen?.modelId}, or choose another provider.</Banner>}
          <SetupProviders presets={settings?.presets ?? []} onSelect={chooseProvider} />
        </>}
      </>}
      {step === "protect" && <section class="setup-step" aria-labelledby="setup-step-protect">
        <h2 id="setup-step-protect">Protect hosted chats</h2>
        <InfoTip label="privacy protection">Your assistant is hosted, so prompts leave this computer. Privacy protection replaces personal details with placeholders before a prompt is sent, then puts them back in the reply.</InfoTip>
        <div class="setup-privacy-panel"><ProtectState status={status} /></div>
      </section>}
      {step === "network" && <section class="setup-step" aria-labelledby="setup-step-network">
        <h2 id="setup-step-network">Pick a network</h2>
        {network ? <><Banner tone="info" title={`${network.profile.label} is the active network.`} />{network.choice === "localnet" && <LocalnetWalletSteps rpcUrl={network.profile.safeOrigin} />}</> : <div class="setup-network-options"><NetworkPresets status={status} onActivated={(profile, choice) => setNetwork({ profile, choice })} /></div>}
      </section>}
    </div>
    <footer class="fr-foot">
      {at > 0 && <Button variant="quiet" onClick={back}>Back</Button>}
      <span class="hint">{step === "assistant" ? provider ? modelReady ? "Connection verified · ready to continue" : "Choose a model to test it, then continue" : hasModel ? "Your assistant is ready" : "Choose a provider to continue" : step === "network" && !network ? SKIP_NETWORK : step === "protect" ? "Privacy protection runs on this computer" : "Ready to chat"}</span>
      {step === "assistant" && (provider ? <Button variant="primary" type="submit" form="setup-model" disabled={!modelReady}>Continue <span aria-hidden="true">→</span></Button> : <Button variant="primary" disabled={!hasModel} onClick={next}>Continue <span aria-hidden="true">→</span></Button>)}
      {step === "protect" && <Button variant="primary" onClick={next}>Continue <span aria-hidden="true">→</span></Button>}
      {step === "network" && <Button variant={network ? "primary" : "secondary"} onClick={() => void finish()}>{network ? "Start chatting" : "Skip for now"}</Button>}
    </footer>
  </>;
}

// Hosted chats always use privacy protection: Go starts the detector when a hosted model is
// activated, so setup shows its state until it is ready (design 3.1 step 2).
function ProtectState({ status }: { status: StatusState }) {
  const detector = status.status?.services.find((s) => s.service === "detector");
  useEffect(() => status.retry(), []);
  return (
    <div class="srow">
      <b>Protect names in hosted chats</b>
      {detector && detector.mode !== "off" ? (
        <p class="field-help" role="status">
          <Badge tone={stateTone[detector.state]}>{stateText[detector.state]}</Badge> {detector.message}
        </p>
      ) : (
        <p class="field-help" role="status"><Badge>{stateText.starting}</Badge></p>
      )}
    </div>
  );
}

// The app cannot add the network to MetaMask, because DA-14 does not allow wallet_addEthereumChain.
// So setup shows the values to type (design 7).
function LocalnetWalletSteps({ rpcUrl }: { rpcUrl: string }) {
  return (
    <section class="card card-pad" aria-labelledby="setup-localnet-wallet">
      <h3 class="card-title" id="setup-localnet-wallet">
        Add the local test network to MetaMask
      </h3>
      <div class="setup-wallet-steps">
        <CommandSnippet step={1} label="Open MetaMask's network menu" description="Choose to add a network by hand." />
        <CommandSnippet step={2} label="Fill in these four fields" description="Copy each value into the field with the same name.">
          <div class="copy-fields">
            <CopyField label="Network name" value="Local test network" />
            <CopyField label="RPC URL" value={rpcUrl} />
            <CopyField label="Chain ID" value="31337" />
            <CopyField label="Currency symbol" value="ETH" />
          </div>
        </CommandSnippet>
        <CommandSnippet step={3} label="Save, then switch MetaMask to it" />
      </div>
      <p class="field-help">
        If you reset the local test network later, also clear MetaMask's activity for it, so the two agree again.
      </p>
    </section>
  );
}
