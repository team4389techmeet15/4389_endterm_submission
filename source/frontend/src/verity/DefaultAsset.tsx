import { useEffect, useState } from "preact/hooks";
import { desktopAPI, type GetMemoryResponse } from "../bridge/api";
import { describeThrown, errorCode } from "../lib/errors";
import { toast } from "../state/app";
import { Skeleton } from "../ui/controls";
import { Dropdown } from "./Dropdown";

// The asset a payment uses when the chat names none. It is a saved preference (memory), shown on the Wallet page.
export function DefaultAssetSetting() {
  const [memory, setMemory] = useState<GetMemoryResponse | null>(null);
  const [loadError, setLoadError] = useState("");
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    desktopAPI.getMemory().then(setMemory, (err) => setLoadError(describeThrown(err).title));
  }, []);

  async function pick(asset: string): Promise<void> {
    if (saving) return;
    setSaving(true);
    try {
      setMemory(await desktopAPI.setPreferences({ defaultAsset: asset }));
      toast("Default asset saved.");
    } catch (err) {
      toast(describeThrown(err).title, errorCode(err) === "canceled" ? "neutral" : "error");
    } finally {
      setSaving(false);
    }
  }

  if (loadError) return <p class="field-help" role="alert">{loadError}</p>;
  if (!memory) return <div aria-busy="true"><Skeleton lines={1} /></div>;
  const options = [{ id: "", label: "Not set" }, ...memory.assetChoices.map((a) => ({ id: a, label: a }))];
  return (
    <div class="srow">
      <b>Default asset</b>
      <Dropdown label="Default asset" options={options} value={memory.preferences.defaultAsset} onPick={(v) => void pick(v)} />
    </div>
  );
}
