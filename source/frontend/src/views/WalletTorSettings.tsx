import { useEffect, useState } from "preact/hooks";
import { desktopAPI } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { toast } from "../state/app";
import { CommandSnippet, CopyButton, Toggle } from "../ui/controls";
import { RecordToggle } from "./ActionRecordView";
import type { StatusState } from "./StatusPanel";

// DA-79: the wallet RPC relay, which the user sets by hand as Sepolia's RPC (wallets such
// as MetaMask do not let an app change Sepolia). Shown while the app's Tor is on, for the
// wallet in the user's own browser.
export function WalletRPCNote({ status }: { status: StatusState }) {
  const [url, setUrl] = useState("");
  const [scope, setScope] = useState("");
  const torMode = status.status?.services.find((s) => s.service === "tor")?.mode;
  const torOn = !!torMode && torMode !== "off";
  useEffect(() => {
    if (torOn && !url) {
      void desktopAPI.getWalletRPC().then((v) => { setUrl(v.url); setScope(v.scope); }, () => setUrl(""));
    }
  }, [torOn, url]);
  if (!torOn) return null;
  return (
    <section class="card card-pad-sm wallet-relay" aria-labelledby="wallet-relay-start">
      <h4 class="wallet-relay-title" id="wallet-relay-start">How to start</h4>
      <p class="field-help">Send your wallet's Sepolia requests through this app's Tor. Do this once in your wallet.</p>
      <div class="setup-wallet-steps">
        <CommandSnippet step={1} label="Open your wallet's network settings" description="In MetaMask: Settings, then Networks." />
        <CommandSnippet step={2} label="Add an RPC address to Sepolia" description="Choose Sepolia, then Add RPC URL." />
        <CommandSnippet step={3} label="Paste this address and save" description='Give it a name such as "Access Layer".'>
          {url && (
            <div class="relay-url">
              {/* The long key in the path is shortened on screen; Copy copies the whole address. */}
              <code class="relay-url-text" title={url}>{url.replace(/([0-9a-f]{8})[0-9a-f]{40,}([0-9a-f]{6})/, "$1…$2")}</code>
              <CopyButton text={url} label="Copy" />
            </div>
          )}
        </CommandSnippet>
        <CommandSnippet step={4} label="Make it Sepolia's default RPC" />
      </div>
      <p class="field-help">
        The relay works while this app's network is Sepolia and Access Layer is open. If you turn Tor off, the relay sends your wallet's requests directly to your RPC provider. To undo, select your old Sepolia RPC again.
      </p>
      {/* Every relay request is filed under one scope, so its record lists what reached the RPC provider. */}
      {scope && <RecordToggle scope={scope} label="Wallet relay activity" />}
    </section>
  );
}

// DA-83: the wallet browser through Tor. The helper host opens it as a separate Chromium
// profile whose whole traffic uses the app's Tor. Turning it on turns the app's Tor on,
// and turning Tor off turns it off (Go keeps the two tied).
export function WalletBrowserTorSwitch({ status }: { status: StatusState }) {
  const [browserTor, setBrowserTor] = useState<{ enabled: boolean; torOn: boolean } | null>(null);
  const torMode = status.status?.services.find((s) => s.service === "tor")?.mode;
  // Read again when Tor changes above, since turning Tor off turns this switch off.
  useEffect(() => {
    void desktopAPI.getWalletBrowserTor().then(setBrowserTor, () => setBrowserTor(null));
  }, [torMode]);
  if (!browserTor) return null;
  return (
    <div class="card card-pad-sm">
      <Toggle
        label="Open the wallet browser through Tor"
        checked={browserTor.enabled}
        description={"A separate browser profile whose traffic, your wallet included, goes through the app's Tor." + (browserTor.torOn ? "" : " Turning this on also turns on Tor.")}
        info="Opens Chrome, Brave, Edge, Chromium, Vivaldi or Opera as a separate profile. Install your wallet extension once in that profile. If it cannot start through Tor, nothing opens."
        onChange={(want) =>
          void desktopAPI.setWalletBrowserTor({ enabled: want }).then(
            (next) => {
              setBrowserTor(next);
              // Tor may have been turned on with it: refresh the Tor switch above.
              status.retry();
            },
            (err: unknown) => toast(describeThrown(err).title, "error")
          )
        }
      />
    </div>
  );
}
