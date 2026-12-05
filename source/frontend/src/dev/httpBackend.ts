// Dev-only transport to the real Go core (`go run -tags devserver ./cmd/desktop`), for
// testing in an ordinary browser. Vite proxies /__dev to the devserver. Never in dist/.
export function installHttpBackend(emit: (raw: unknown) => void): { postMessage(payload: string): Promise<unknown> } {
  const events = new EventSource("/__dev/notices");
  events.onmessage = (e) => {
    try {
      emit(JSON.parse(e.data as string));
    } catch {
      // Ignore a malformed notice, as the native bus does.
    }
  };
  return {
    async postMessage(payload: string): Promise<unknown> {
      const res = await fetch("/__dev/api", { method: "POST", body: payload, headers: { "Content-Type": "application/json" } });
      return res.text();
    },
  };
}

/** Reports a page running against the devserver (`?backend=http`). */
export function isHttpBackend(): boolean {
  return new URLSearchParams(window.location.search).get("backend") === "http";
}

/**
 * Stands in for the native file dialog when the UI runs in a browser against the devserver:
 * opens the browser's file picker for a PDF or an image and hands the file to the devserver,
 * whose AttachDocument then takes it. Resolves false when the user cancels.
 */
export function pickDocumentForDevserver(): Promise<boolean> {
  return new Promise((resolve) => {
    const input = document.createElement("input");
    input.type = "file";
    input.accept = "application/pdf,image/png,image/jpeg,image/heic,image/tiff,image/webp";
    input.addEventListener("cancel", () => resolve(false));
    input.addEventListener("change", async () => {
      const file = input.files?.[0];
      if (!file) {
        resolve(false);
        return;
      }
      const res = await fetch(`/__dev/upload?name=${encodeURIComponent(file.name)}`, { method: "POST", body: file });
      resolve(res.ok);
    });
    input.click();
  });
}
