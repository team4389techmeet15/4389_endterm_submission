export interface CardDetails {
  blkNet: string;
  blkV: string;
  model: string;
}

export interface MetalCardController {
  setFace(front: boolean): void;
  setPointer(x: number, y: number): void;
  update(details: CardDetails): void;
  destroy(): void;
}

export function mountMetalCard(host: HTMLElement, canvasWrap: HTMLElement, details: CardDetails, onFailure: () => void): MetalCardController;

export function paintMetalLogo(canvas: HTMLCanvasElement): void;
