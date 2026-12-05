// Package modelcatalog is the single source of the provider models AgentD
// offers by default: their reasoning-effort levels, fast-mode support and
// reference prices. The dashboard reads it through /api/v1/capabilities and
// cost estimation reads its prices, so a refresh happens in one place.
//
// Sources, checked 2026-12-05:
//   - Claude: platform.claude.com models, pricing and effort docs; fast mode
//     from code.claude.com/docs/en/fast-mode (settings fastMode in -p mode).
//   - Codex: `codex debug models` from codex-cli 0.174.0 (listed models, in
//     its priority order, and their supported_reasoning_levels); prices from
//     developers.openai.com/api/docs/models/<id>.
package modelcatalog

// Model is one selectable provider model.
type Model struct {
	ID      string   `json:"id"`
	Efforts []string `json:"efforts"`
	// Fast reports whether AgentD's fast switch is supported for this model
	// (Claude settings fastMode, Codex priority service tier).
	Fast bool `json:"fast"`
	// Reference API prices in USD per million tokens (short-context tier).
	InputPerMTok  float64 `json:"-"`
	OutputPerMTok float64 `json:"-"`
}

// Provider lists one provider's models with the dashboard defaults.
type Provider struct {
	Models        []Model `json:"models"`
	DefaultModel  string  `json:"default_model"`
	DefaultEffort string  `json:"default_effort"`
}

var (
	claudeEfforts   = []string{"low", "medium", "high", "xhigh", "max"}
	codexEfforts    = []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	codexMaxEfforts = []string{"low", "medium", "high", "xhigh", "max"}
)

var catalog = map[string]Provider{
	"claude": {
		DefaultModel: "claude-opus-5-5", DefaultEffort: "high",
		Models: []Model{
			{ID: "claude-opus-5-5", Efforts: claudeEfforts, Fast: true, InputPerMTok: 4, OutputPerMTok: 20},
			{ID: "claude-fable-5-2", Efforts: claudeEfforts, InputPerMTok: 8, OutputPerMTok: 40},
			{ID: "claude-sonnet-5-5", Efforts: claudeEfforts, InputPerMTok: 2, OutputPerMTok: 10},
			// Haiku 5.5 is $0.50/$2.50 for prompts over 100K tokens.
			{ID: "claude-haiku-5-5", Efforts: claudeEfforts, InputPerMTok: 0.10, OutputPerMTok: 0.50},
		},
	},
	"codex": {
		DefaultModel: "gpt-6.2-sol", DefaultEffort: "high",
		Models: []Model{
			{ID: "gpt-6.2-sol", Efforts: codexEfforts, Fast: true, InputPerMTok: 2, OutputPerMTok: 10},
			{ID: "gpt-6.2-astra", Efforts: codexEfforts, Fast: true, InputPerMTok: 8, OutputPerMTok: 40},
			{ID: "gpt-6.1-terra", Efforts: codexEfforts, Fast: true, InputPerMTok: 1, OutputPerMTok: 5},
			{ID: "gpt-6.1-sol", Efforts: codexEfforts, Fast: true, InputPerMTok: 2, OutputPerMTok: 10},
			{ID: "gpt-6-astra", Efforts: codexEfforts, Fast: true, InputPerMTok: 10, OutputPerMTok: 50},
			{ID: "gpt-6-sol", Efforts: codexEfforts, Fast: true, InputPerMTok: 2, OutputPerMTok: 10},
			{ID: "gpt-6-luna", Efforts: codexMaxEfforts, Fast: true, InputPerMTok: 0.10, OutputPerMTok: 0.50},
			{ID: "gpt-5.6-luna", Efforts: codexMaxEfforts, Fast: true, InputPerMTok: 0.20, OutputPerMTok: 1.20},
		},
	},
}

// Current returns a copy of the catalog keyed by provider name.
func Current() map[string]Provider {
	out := make(map[string]Provider, len(catalog))
	for name, provider := range catalog {
		models := make([]Model, len(provider.Models))
		for index, model := range provider.Models {
			model.Efforts = append([]string(nil), model.Efforts...)
			models[index] = model
		}
		provider.Models = models
		out[name] = provider
	}
	return out
}
