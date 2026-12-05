package openai

import (
	"net/http"
	"net/url"
	"strings"

	"accesslayer/internal/egress"
)

// Preset describes an OpenAI-compatible provider configuration as data (DA-09, DA-10).
type Preset struct {
	ID                  string `json:"id"`
	DisplayName         string `json:"displayName"`
	DefaultBaseURL      string `json:"defaultBaseUrl"`
	DefaultModelID      string `json:"defaultModelId"`
	DefaultAuthRequired bool   `json:"defaultAuthRequired"`
	DefaultStream       bool   `json:"defaultStream"`
	IsLocal             bool   `json:"isLocal"`
	// JSONOnly marks a server that takes only the JSON fallback wire; see JSONOnly.
	JSONOnly bool `json:"-"`
}

var builtinPresets = []Preset{
	{
		ID:                  "llama-server",
		DisplayName:         "llama-server",
		DefaultBaseURL:      "http://127.0.0.1:8080/v1",
		DefaultModelID:      "",
		DefaultAuthRequired: false,
		DefaultStream:       true,
		IsLocal:             true,
	},
	{
		ID:                  "ollama",
		DisplayName:         "Ollama",
		DefaultBaseURL:      "http://127.0.0.1:11434/v1",
		DefaultModelID:      "",
		DefaultAuthRequired: false,
		DefaultStream:       true,
		IsLocal:             true,
	},
	{
		ID:                  "lmstudio",
		DisplayName:         "LM Studio",
		DefaultBaseURL:      "http://127.0.0.1:1234/v1",
		DefaultModelID:      "",
		DefaultAuthRequired: false,
		DefaultStream:       true,
		IsLocal:             true,
	},
	{
		ID:                  "openrouter",
		DisplayName:         "OpenRouter",
		DefaultBaseURL:      "https://openrouter.ai/api/v1",
		DefaultModelID:      "openai/gpt-4o-mini",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "openai",
		DisplayName:         "OpenAI",
		DefaultBaseURL:      "https://api.openai.com/v1",
		DefaultModelID:      "gpt-4o-mini",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "groq",
		DisplayName:         "Groq",
		DefaultBaseURL:      "https://api.groq.com/openai/v1",
		DefaultModelID:      "llama-3.1-8b-instant",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "together",
		DisplayName:         "Together",
		DefaultBaseURL:      "https://api.together.xyz/v1",
		DefaultModelID:      "",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "anthropic",
		DisplayName:         "Anthropic",
		DefaultBaseURL:      "https://api.anthropic.com/v1",
		DefaultModelID:      "claude-sonnet-5-5",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "gemini",
		DisplayName:         "Gemini",
		DefaultBaseURL:      "https://generativelanguage.googleapis.com/v1beta/openai",
		DefaultModelID:      "gemini-2.5-flash",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "github-models",
		DisplayName:         "GitHub Models",
		DefaultBaseURL:      "https://models.inference.ai.azure.com",
		DefaultModelID:      "gpt-4o",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		ID:                  "huggingface",
		DisplayName:         "Hugging Face",
		DefaultBaseURL:      "https://router.huggingface.co/v1",
		DefaultModelID:      "Qwen/Qwen2.5-72B-Instruct",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		// A ChatGPT plan, connected with "Sign in with ChatGPT" instead of an API key.
		// Requests use the Responses API; models depend on the signed-in account.
		ID:                  ChatGPTPresetID,
		DisplayName:         "ChatGPT",
		DefaultBaseURL:      "https://api.openai.com/v1",
		DefaultModelID:      "",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
	},
	{
		// The user-started Claude Code companion (cmd/claude-companion). It runs on
		// loopback but relays to Anthropic, so RelaysToHostedProvider marks it hosted.
		ID:                  "claude-code",
		DisplayName:         "Claude Code",
		DefaultBaseURL:      "http://" + ClaudeCodeCompanionHostPort + "/v1",
		DefaultModelID:      "sonnet",
		DefaultAuthRequired: true,
		DefaultStream:       false,
		IsLocal:             false,
		// The companion turns Claude Code's own tools off and takes one JSON choice
		// through response_format, which the JSON fallback wire sends.
		JSONOnly: true,
	},
	{
		ID:                  "custom",
		DisplayName:         "Custom",
		DefaultBaseURL:      "",
		DefaultModelID:      "",
		DefaultAuthRequired: false,
		DefaultStream:       false,
		IsLocal:             false,
	},
}

// Presets returns a fresh slice of supported OpenAI-compatible provider presets.
func Presets() []Preset {
	out := make([]Preset, len(builtinPresets))
	copy(out, builtinPresets)
	return out
}

// PresetByID looks up a preset by its stable ID.
func PresetByID(id string) (Preset, bool) {
	norm := strings.ToLower(strings.TrimSpace(id))
	for _, p := range builtinPresets {
		if p.ID == norm {
			return p, true
		}
	}
	return Preset{}, false
}

// JSONOnly reports whether a connection's server takes only the JSON fallback wire. Every
// other connection uses native tool calls. The Anthropic and ChatGPT adapters have no JSON
// wire, also for a connection whose address is Anthropic's.
func JSONOnly(presetID, canonicalBaseURL string) bool {
	if IsAnthropic(presetID, canonicalBaseURL) || IsChatGPTPlan(presetID) {
		return false
	}
	p, ok := PresetByID(presetID)
	return ok && p.JSONOnly
}

// IsOpenRouter reports whether presetID or canonicalBaseURL targets OpenRouter.
func IsOpenRouter(presetID, canonicalBaseURL string) bool {
	if strings.EqualFold(strings.TrimSpace(presetID), "openrouter") {
		return true
	}
	if u, err := url.Parse(canonicalBaseURL); err == nil {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai") {
			return true
		}
	}
	return false
}

// ClaudeCodeCompanionHostPort is the fixed loopback address of cmd/claude-companion.
const ClaudeCodeCompanionHostPort = "127.0.0.1:42874"

// RelaysToHostedProvider reports whether a base URL or origin points at a loopback relay
// that forwards requests to a hosted provider. Such a destination is loopback for egress
// but hosted for privacy: balances are rounded and the UI says messages leave the Mac.
func RelaysToHostedProvider(urlOrOrigin string) bool {
	u, err := url.Parse(strings.TrimSpace(urlOrOrigin))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") && u.Host == ClaudeCodeCompanionHostPort
}

// IsAnthropic reports whether presetID or canonicalBaseURL targets Anthropic's Messages API.
func IsAnthropic(presetID, canonicalBaseURL string) bool {
	if strings.EqualFold(strings.TrimSpace(presetID), "anthropic") {
		return true
	}
	if u, err := url.Parse(canonicalBaseURL); err == nil {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "api.anthropic.com" {
			return true
		}
	}
	return false
}

// RouteSet holds the relative routes declared on a ModelEndpoint for a given preset and base URL.
type RouteSet struct {
	AuthProbePath string
	ModelsPath    string
	ChatPath      string
}

// ResolveRoutes computes the relative paths appended to canonicalBaseURL for Probe and Step.
// OpenRouter uses authenticated GET /api/v1/key because /api/v1/models answers unauthenticated (DA-09).
func ResolveRoutes(presetID, canonicalBaseURL string) RouteSet {
	var basePath string
	if u, err := url.Parse(canonicalBaseURL); err == nil {
		basePath = strings.TrimRight(u.Path, "/")
	}

	if IsChatGPTPlan(presetID) {
		return RouteSet{
			AuthProbePath: "/models",
			ModelsPath:    "/models",
			ChatPath:      "/responses",
		}
	}

	if IsAnthropic(presetID, canonicalBaseURL) {
		if strings.HasSuffix(basePath, "/v1") {
			return RouteSet{
				AuthProbePath: "/models",
				ModelsPath:    "/models",
				ChatPath:      "/messages",
			}
		}
		return RouteSet{
			AuthProbePath: "/v1/models",
			ModelsPath:    "/v1/models",
			ChatPath:      "/v1/messages",
		}
	}

	if IsOpenRouter(presetID, canonicalBaseURL) {
		if strings.HasSuffix(basePath, "/api/v1") {
			return RouteSet{
				AuthProbePath: "/key",
				ModelsPath:    "/models",
				ChatPath:      "/chat/completions",
			}
		}
		return RouteSet{
			AuthProbePath: "/api/v1/key",
			ModelsPath:    "/api/v1/models",
			ChatPath:      "/api/v1/chat/completions",
		}
	}

	return RouteSet{
		AuthProbePath: "/models",
		ModelsPath:    "/models",
		ChatPath:      "/chat/completions",
	}
}

// AllowedRoutes returns the exact egress.Route allow-list for constructing a ModelEndpoint.
func (rs RouteSet) AllowedRoutes() []egress.Route {
	routes := []egress.Route{
		{Method: http.MethodGet, Path: rs.ModelsPath},
		{Method: http.MethodPost, Path: rs.ChatPath},
	}
	if rs.AuthProbePath != "" && rs.AuthProbePath != rs.ModelsPath {
		routes = append(routes, egress.Route{Method: http.MethodGet, Path: rs.AuthProbePath})
	}
	return routes
}
