export interface WaveOptions {
  type: "center";
  palette: { colors: number[][]; ahead: number[]; behind: number[] };
  source: HTMLElement;
  revealed: boolean;
  live: false;
  prewarm: false;
  capture: (request: { slot: "content" | "revealed"; width: number; height: number; scale: number }) => HTMLCanvasElement;
  onFinish?: (revealed: boolean) => void;
}

export class WaveController {
  constructor(root: HTMLElement, content: HTMLElement, revealed: HTMLElement);
  update(options: WaveOptions): void;
  prepare(): Promise<void>;
  destroy(): void;
  readonly debug: { mode: string | null; webgl: boolean; progress: number; content: { ready: boolean }; revealed: { ready: boolean } };
}
