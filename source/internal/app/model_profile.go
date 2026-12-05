package app

import (
	"strings"

	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/store"
)

// profileForConnection returns the built-in profile of a saved model connection. A server
// that takes only the JSON fallback wire (the Claude Code companion) gets json_fallback.
// Otherwise a connection whose requests can leave this computer (modelIsRemote, which also
// counts loopback relays to hosted providers) gets hosted_native, and any other local_native.
func profileForConnection(mc store.ModelConnection) model.Profile {
	if openai.JSONOnly(mc.Preset, mc.SafeOrigin) {
		return model.JSONFallback()
	}
	if modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin) {
		return model.HostedNative()
	}
	return model.LocalNative()
}

// parseReasoningEffort validates an optional SendChat reasoningEffort value. Empty defaults
// to EffortBalanced; any value other than fast, balanced, or thorough is rejected.
func parseReasoningEffort(raw string) (model.Effort, error) {
	switch strings.TrimSpace(raw) {
	case "", string(model.EffortBalanced):
		return model.EffortBalanced, nil
	case string(model.EffortFast):
		return model.EffortFast, nil
	case string(model.EffortThorough):
		return model.EffortThorough, nil
	default:
		return "", NewError("invalid_params", "reasoningEffort must be fast, balanced, or thorough")
	}
}

// systemPromptForEffort appends a concise effort guidance line for fast or thorough turns.
// Balanced keeps the base prompt byte-identical so default prompt prefixes stay stable.
func systemPromptForEffort(base string, effort model.Effort) string {
	var line string
	switch model.NormalizeEffort(string(effort)) {
	case model.EffortFast:
		line = "Keep replies concise and avoid unnecessary extra read calls."
	case model.EffortThorough:
		line = "Double-check balances, allowances, and recipient details with read tools before answering or drafting actions."
	default:
		return base
	}
	if base != "" && !strings.HasSuffix(base, "\n") {
		base += "\n"
	}
	return base + line + "\n"
}
