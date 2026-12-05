import type { ReasoningEffort } from "../bridge/api";
import { useStore } from "../lib/store";
import { shortAddress } from "../lib/format";
import { navigate, signOut, store } from "../state/app";
import { setEffort, useEffort } from "../state/effort";
import { useExecutionConfig } from "../views/AdvancedSettings";
import { useStatus } from "../views/StatusPanel";
import { copyText } from "./copy";
import { ICopy, IOut, IPerson } from "./icons";
import { Segmented } from "./Segmented";
import { Button } from "./SettingsButton";
import { SettingsCard } from "./SettingsCard";
import { RailgunWallet } from "./RailgunPanel";
import { KeychainPanel } from "../views/SettingsParts";
import { ModelsCard, NetworkCard, PrivacyCard, PrivacyChecksCard, WebSearchCard } from "./SettingsSections";

const EFFORTS = [
  { id: "fast", label: "Fast" },
  { id: "balanced", label: "Balanced" },
  { id: "thorough", label: "Thorough" },
];

function AccountCard() {
  const address = useStore(store, (s) => (s.wallet?.connected ? s.wallet.address : undefined));
  return (
    <SettingsCard title="Account">
      <div class="sc-acct">
        <span class="ava" style={{ margin: "0", pointerEvents: "none", width: "40px", height: "40px" }}><IPerson size={22} /></span>
        <div><b>You</b><small title={address}>{address ? shortAddress(address) : "No wallet connected"}</small></div>
      </div>
      <div class="sc-foot"><Button size="sm" onClick={() => void signOut()}><IOut />Sign out</Button></div>
    </SettingsCard>
  );
}

// The model new chats use, and how hard it thinks.
function ModelCard() {
  const effort = useEffort();
  const model = useStore(store, (s) => s.settings?.models.find((m) => m.isDefault));
  return (
    <SettingsCard title="Model">
      <div class="srow">
        <div style={{ minWidth: "0" }}>
          <b>{model?.label ?? "No model"}</b>
          {model && <small class="mono">{model.modelId}</small>}
        </div>
        <Button size="sm" onClick={() => document.getElementById("settings-assistant")?.scrollIntoView({ behavior: "smooth" })}>Change</Button>
      </div>
      <div class="sc-f">
        <b>Reasoning effort</b>
        <Segmented items={EFFORTS} value={effort} onChange={(v) => setEffort(v as ReasoningEffort)} />
      </div>
    </SettingsCard>
  );
}

function WalletCard() {
  const address = useStore(store, (s) => (s.wallet?.connected ? s.wallet.address : undefined));
  return (
    <SettingsCard id="settings-wallet" title="Wallet" cls="sc-wide">
      <div class="srow">
        <div style={{ minWidth: "0" }}>
          <b class="mono" style={{ fontSize: "13.5px", overflow: "hidden", textOverflow: "ellipsis" }}>{address ?? "No wallet connected"}</b>
          <small>{address ? "Wallet in your browser · reported address" : "Connect to send payments"}</small>
        </div>
        {address ? (
          <div style={{ display: "flex", gap: "8px", flexShrink: "0" }}>
            <Button size="sm" onClick={() => void copyText(address, "Address copied")}><ICopy />Copy</Button>
            <Button size="sm" onClick={() => navigate({ view: "wallet" })}>Open wallet</Button>
            <Button size="sm" variant="destructive" onClick={() => void signOut()}>Disconnect</Button>
          </div>
        ) : (
          <Button size="sm" variant="primary" onClick={() => navigate({ view: "connect" })}>Connect wallet</Button>
        )}
      </div>
    </SettingsCard>
  );
}

export function SettingsView() {
  const status = useStatus();
  const exec = useExecutionConfig();
  // The Keychain shows only when it needs attention: saved keys depend on it.
  const keychainProblem = useStore(store, (s) => (s.settings?.keychainStatus ?? "ok") !== "ok");
  return (
    <div class="scroller">
      <div class="page" id="stPage">
        <h1 class="ph1">Settings</h1>
        <div class="st-grid">
          {keychainProblem && (
            <SettingsCard id="settings-security" title="Keychain" cls="sc-full">
              <KeychainPanel />
            </SettingsCard>
          )}
          <AccountCard />
          <ModelCard />
          <WalletCard />
          <RailgunWallet />
          <ModelsCard />
          <PrivacyCard status={status} />
          <NetworkCard status={status} />
          <PrivacyChecksCard status={status} exec={exec} />
          <WebSearchCard exec={exec} />
        </div>
      </div>
    </div>
  );
}
