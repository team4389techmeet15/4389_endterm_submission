import { writeClipboard } from "../lib/clipboard";
import { toast } from "../state/app";

// The reference's V.copy: copies text and says so in a toast.
export async function copyText(text: string, label: string): Promise<void> {
  try {
    await writeClipboard(text);
    toast(label);
  } catch {
    toast("Copy failed.", "error");
  }
}
