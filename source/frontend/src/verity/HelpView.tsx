import type { ComponentChildren } from "preact";
import { navigate, newConversation, openSettings } from "../state/app";
import { IChat, IClock, IShield, IWallet } from "./icons";
import { Button } from "./SettingsButton";
import { SettingsCard } from "./SettingsCard";
import { openTray } from "./Tray";

function HelpTile({ icon, title, text, action, onClick }: { icon: ComponentChildren; title: string; text: string; action: string; onClick: (e: MouseEvent) => void }) {
  return (
    <div class="sh-tile">
      <span class="sh-ic">{icon}</span>
      <b>{title}</b>
      <small>{text}</small>
      <Button size="sm" onClick={onClick}>{action}</Button>
    </div>
  );
}

// Help has its own page, apart from Settings.
export function HelpView() {
  return (
    <div class="scroller">
      <div class="page" id="helpPage">
        <h1 class="ph1">Help</h1>
        <div class="st-grid">
          <SettingsCard id="stHelp" title="Getting started" cls="sc-full">
            <div class="sh-grid">
              <HelpTile icon={<IShield />} title="How grants work" text="Limits you approve once so Verity can pay without a wallet prompt" action="Open Grants" onClick={() => navigate({ view: "approvals" })} />
              <HelpTile icon={<IChat />} title="Ask in chat" text="Describe what you want in plain words, like “Send 0.01 ETH to alice.eth”" action="Start a chat" onClick={() => void newConversation()} />
              <HelpTile
                icon={<IClock />}
                title="Notifications"
                text="Payments made for you and money you receive"
                action="View"
                onClick={(e) => {
                  e.stopPropagation();
                  openTray();
                }}
              />
              <HelpTile icon={<IWallet />} title="Something not working?" text="Each part shows its state in Settings, next to where you set it up: models, privacy, network, and privacy and checks" action="Open Settings" onClick={() => openSettings()} />
            </div>
          </SettingsCard>
        </div>
      </div>
    </div>
  );
}
