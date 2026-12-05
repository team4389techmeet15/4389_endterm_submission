import type { ReasoningEffort } from "../bridge/api";
import { createStore, useStore } from "../lib/store";

const STORAGE_KEY = "verity.reasoningEffort";

function normalizeEffort(raw: unknown): ReasoningEffort {
  if (raw === "fast" || raw === "balanced" || raw === "thorough") {
    return raw;
  }
  return "balanced";
}

function loadSavedEffort(): ReasoningEffort {
  try {
    return normalizeEffort(window.localStorage.getItem(STORAGE_KEY));
  } catch {
    return "balanced";
  }
}

export const effortStore = createStore<{ effort: ReasoningEffort }>({ effort: loadSavedEffort() });

export function getEffort(): ReasoningEffort {
  return effortStore.get().effort;
}

export function setEffort(effort: ReasoningEffort): void {
  const next = normalizeEffort(effort);
  effortStore.set({ effort: next });
  try {
    window.localStorage.setItem(STORAGE_KEY, next);
  } catch {
    // Storage may be unavailable in restricted contexts; keep the in-memory value.
  }
}

export function useEffort(): ReasoningEffort {
  return useStore(effortStore, (s) => s.effort);
}
