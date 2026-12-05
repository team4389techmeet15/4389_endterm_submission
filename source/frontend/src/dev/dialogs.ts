// DEV ONLY. Simulates the native NSAlert dialogs that Go shows outside the WebView.

export type DialogMode = "ask" | "accept" | "decline";

export interface DevConfirm {
  type: "confirm";
  title: string;
  message: string;
  detail: string;
  confirmLabel: string;
  destructive?: boolean;
}

export interface DevSecret {
  type: "secret";
  title: string;
  message: string;
  placeholder: string;
}

export type DevDialog = (DevConfirm | DevSecret) & { id: number; resolve: (r: { ok: boolean; value: string }) => void };

type Listener = (dialogs: DevDialog[]) => void;

let queue: DevDialog[] = [];
let seq = 1;
const listeners = new Set<Listener>();

export function onDialogs(l: Listener): () => void {
  listeners.add(l);
  l(queue);
  return () => {
    listeners.delete(l);
  };
}

function publish(): void {
  for (const l of listeners) {
    l(queue);
  }
}

export function askDialog(
  mode: DialogMode,
  spec: DevConfirm | DevSecret,
  autoValue: string
): Promise<{ ok: boolean; value: string }> {
  if (mode !== "ask") {
    return new Promise((resolve) =>
      window.setTimeout(() => resolve({ ok: mode === "accept", value: autoValue }), 900)
    );
  }
  return new Promise((resolve) => {
    const id = seq++;
    queue = [
      ...queue,
      {
        ...spec,
        id,
        resolve: (r) => {
          queue = queue.filter((d) => d.id !== id);
          publish();
          resolve(r);
        },
      },
    ];
    publish();
  });
}
