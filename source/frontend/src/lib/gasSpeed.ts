import { createStore } from "./store";

export type GasSpeed = "low" | "mid" | "high";
export const gasSpeeds: { id: GasSpeed; label: string; hint: string }[] = [
  { id: "low", label: "Low", hint: "Lower priority" },
  { id: "mid", label: "Mid", hint: "Standard priority" },
  { id: "high", label: "High", hint: "Higher priority" },
];
export const gasPreference = createStore<{ speed: GasSpeed }>({ speed: "mid" });
