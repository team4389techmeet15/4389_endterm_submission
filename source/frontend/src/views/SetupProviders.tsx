import type { Preset } from "../bridge/api";
import { OPENROUTER_SIGN_IN, presetForChoice } from "./ModelEditor";

const PROVIDERS: Record<string, [string, string]> = {
  "llama-server": ["llama.cpp", "Local llama-server"],
  ollama: ["Ollama", "Models pulled with Ollama"],
  lmstudio: ["LM Studio", "LM Studio’s local server"],
  openrouter: ["OpenRouter", "Many models, one key"],
  [OPENROUTER_SIGN_IN]: ["OpenRouter", "Sign in, no key to copy"],
  openai: ["OpenAI", "OpenAI API"],
  groq: ["Groq", "Fast open models"],
  together: ["Together", "Open models, hosted"],
  anthropic: ["Anthropic", "Claude API"],
  gemini: ["Gemini", "Google AI Studio"],
  "github-models": ["GitHub Models", "Via your GitHub account"],
  huggingface: ["Hugging Face", "Inference Providers"],
  chatgpt: ["ChatGPT", "Use your ChatGPT plan"],
  "claude-code": ["Claude Code", "Your Claude Code sign-in"],
};
const SUBSCRIPTIONS = ["chatgpt", "claude-code", OPENROUTER_SIGN_IN];

export function setupProvider(preset: Preset): [string, string] {
  return PROVIDERS[preset.id] ?? [preset.displayName, preset.defaultBaseUrl || "Your own endpoint"];
}

// Groups the backend's supported providers in the reference's first-run picker.
export function SetupProviders({ presets, onSelect }: { presets: Preset[]; onSelect: (id: string) => void }) {
  const groups = [
    { title: "On this computer", hint: "Prompts never leave this computer", items: presets.filter((p) => p.isLocal && !SUBSCRIPTIONS.includes(p.id)) },
    { title: "Hosted, with an API key", hint: "Paste a key from the provider’s dashboard", items: presets.filter((p) => !p.isLocal && !SUBSCRIPTIONS.includes(p.id)) },
    { title: "Subscriptions", hint: "Sign in with an account you already have", items: SUBSCRIPTIONS.flatMap((id) => presetForChoice(presets, id) ?? []) },
  ];
  return <>{groups.map((group) => <section class="pgrp" key={group.title} aria-label={group.title}>
    <div class="pg-h"><h3>{group.title}</h3><small>{group.hint}</small></div>
    <div class="pgrid">{group.items.map((preset) => {
      const [name, subtitle] = setupProvider(preset);
      return <button class="pcard" type="button" key={preset.id} onClick={() => onSelect(preset.id)}><b>{name}</b><small>{subtitle}</small></button>;
    })}</div>
  </section>)}</>;
}
