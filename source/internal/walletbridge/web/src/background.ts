import { startOnboardingBackground } from "../../../../frontend/src/lib/onboardingBackground";

// Starts the shared onboarding background behind wallet requests.
export function startWalletBackground(): void {
  const svg = document.querySelector<SVGSVGElement>("#wallet-background-lines");
  const canvas = document.querySelector<HTMLCanvasElement>("#wallet-background-glow");
  if (svg && canvas) startOnboardingBackground(svg, canvas);
}
