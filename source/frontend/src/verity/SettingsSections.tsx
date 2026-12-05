import { useState } from "preact/hooks";
import { useStore } from "../lib/store";
import { store, toast } from "../state/app";
import { useInfo } from "../ui/controls";
import { ModelEditor } from "../views/ModelEditor";
import { ModelRow, RpcRow } from "../views/ConnectionRows";
import { RpcEditor } from "../views/SettingsParts";
import { NetworkPresets } from "../views/NetworkPresets";
import { PrivacyDetectorPanel } from "../views/PrivacySettings";
import type { StatusState } from "../views/StatusPanel";
import { PrivacyChecks, WebSearchSettings, type ExecState } from "../views/AdvancedSettings";
import { WalletBrowserTorSwitch, WalletRPCNote } from "../views/WalletTorSettings";
import { fieldInfo } from "../views/fieldInfo";
import { Button } from "./SettingsButton";
import { SettingsCard } from "./SettingsCard";

type Shared = { status: StatusState };

export function ModelsCard() {
  const settings = useStore(store, (s) => s.settings);
  const [adding, setAdding] = useState(false);
  return (
    <SettingsCard id="settings-assistant" title="Models" cls="sc-full">
      {settings?.models.length === 0 && !adding && <div class="srow"><small>No model connections. Add one to start chatting.</small></div>}
      <div>{settings?.models.map((m) => <ModelRow key={m.id} model={m} />)}</div>
      {adding ? (
        <div>
          <h3>New model connection</h3>
          <ModelEditor
            onCancel={() => setAdding(false)}
            onActivated={(c) => {
              setAdding(false);
              toast(`${c.label} is active.`);
            }}
          />
        </div>
      ) : (
        <div class="sc-foot"><Button size="sm" onClick={() => setAdding(true)}>Add model</Button></div>
      )}
    </SettingsCard>
  );
}

export function PrivacyCard({ status }: Shared) {
  return (
    <SettingsCard id="settings-privacy" title="Privacy" cls="sc-full">
      <PrivacyDetectorPanel status={status} />
    </SettingsCard>
  );
}

function NetworkHeading() {
  const about = useInfo("Network", fieldInfo.network);
  return (
    <>
      <div class="field-label-group">
        <h2 id="settings-network-h">Network</h2>
        {about.button}
      </div>
      {about.panel}
    </>
  );
}

export function NetworkCard({ status }: Shared) {
  const settings = useStore(store, (s) => s.settings);
  const [adding, setAdding] = useState(false);
  return (
    <section class="scard sc-full" id="settings-network" aria-labelledby="settings-network-h">
      <div class="sc-h">
        <NetworkHeading />
      </div>
      <NetworkPresets status={status} onActivated={(p) => toast(`${p.label} is now the active network.`)} />
      {settings?.activeRpcId === "" && <div class="srow"><small>No network is active.</small></div>}
      <div class="sc-h" id="set-saved-networks">
        <h4>Saved networks</h4>
      </div>
      {settings && settings.rpcs.length > 0 && <div>{settings.rpcs.map((r) => <RpcRow key={r.id} rpc={r} />)}</div>}
      {adding ? (
        <div>
          <b>New network</b>
          <RpcEditor
            onCancel={() => setAdding(false)}
            onActivated={(p) => {
              setAdding(false);
              toast(`${p.label} saved.`);
            }}
          />
        </div>
      ) : (
        <div class="sc-foot"><Button size="sm" onClick={() => setAdding(true)}>Add network</Button></div>
      )}
    </section>
  );
}

export function BrowserHeading() {
  const about = useInfo("Wallet browser", fieldInfo.walletBrowser);
  return (
    <>
      <div class="field-label-group">
        <h2 class="group-title" id="set-browser">Wallet browser</h2>
        {about.button}
      </div>
      {about.panel}
    </>
  );
}

export function PrivacyChecksCard({ status, exec }: Shared & { exec: ExecState }) {
  return (
    <SettingsCard id="settings-checks" title="Privacy and checks" cls="sc-full">
      <PrivacyChecks status={status} exec={exec} />
      <WalletBrowserTorSwitch status={status} />
      <WalletRPCNote status={status} />
    </SettingsCard>
  );
}

export function WebSearchCard({ exec }: { exec: ExecState }) {
  return (
    <SettingsCard id="settings-search" title="Web search" cls="sc-full">
      <WebSearchSettings exec={exec} />
    </SettingsCard>
  );
}
