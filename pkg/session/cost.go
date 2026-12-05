package session

import "github.com/danieliser/agentruntime/pkg/modelcatalog"

// EstimateCost returns a ballpark cost in USD based on token counts and model name.
// Uses published per-token pricing. Returns 0 if model is unknown.
// This is a heuristic fallback — prefer agent-reported cost_usd when available.
func EstimateCost(model string, inputTokens, outputTokens int) float64 {
	p, ok := modelPricing[model]
	if !ok {
		// Longest prefix match for versioned model IDs (e.g. "claude-sonnet-4-6-20260101").
		// Longest wins so "claude-opus-5-..." matches "claude-opus-5", not the "claude" alias.
		best := -1
		for prefix, pricing := range modelPricing {
			if len(model) > len(prefix) && model[:len(prefix)] == prefix && len(prefix) > best {
				p = pricing
				best = len(prefix)
				ok = true
			}
		}
		if !ok {
			return 0
		}
	}
	return float64(inputTokens)*p.InputPerToken + float64(outputTokens)*p.OutputPerToken
}

type tokenPricing struct {
	InputPerToken  float64
	OutputPerToken float64
}

// modelPricing joins the current catalog's prices with historical models kept
// for estimating past sessions. Catalog entries win, so a refresh lives in
// pkg/modelcatalog alone. Per-token = per-million-token price / 1_000_000;
// actual subscription usage (Claude plans, Codex OAuth) differs.
var modelPricing = func() map[string]tokenPricing {
	prices := make(map[string]tokenPricing, len(historicalPricing)+16)
	for key, value := range historicalPricing {
		prices[key] = value
	}
	for _, provider := range modelcatalog.Current() {
		for _, model := range provider.Models {
			prices[model.ID] = tokenPricing{InputPerToken: model.InputPerMTok / 1e6, OutputPerToken: model.OutputPerMTok / 1e6}
		}
	}
	return prices
}()

// Standard short-context reference pricing for models no longer offered by
// default, checked against the providers' price pages on 2026-12-05.
var historicalPricing = map[string]tokenPricing{
	// Claude 5 family (previous point releases)
	"claude-fable-5-1": {InputPerToken: 10.0 / 1e6, OutputPerToken: 50.0 / 1e6},
	"claude-fable-5":   {InputPerToken: 10.0 / 1e6, OutputPerToken: 50.0 / 1e6},
	"claude-opus-5":    {InputPerToken: 5.0 / 1e6, OutputPerToken: 25.0 / 1e6},
	"claude-sonnet-5":  {InputPerToken: 2.0 / 1e6, OutputPerToken: 10.0 / 1e6},
	// Claude 4.x
	"claude-opus-4-8":   {InputPerToken: 5.0 / 1e6, OutputPerToken: 25.0 / 1e6},
	"claude-opus-4-7":   {InputPerToken: 5.0 / 1e6, OutputPerToken: 25.0 / 1e6},
	"claude-opus-4-6":   {InputPerToken: 5.0 / 1e6, OutputPerToken: 25.0 / 1e6},
	"claude-opus-4-5":   {InputPerToken: 5.0 / 1e6, OutputPerToken: 25.0 / 1e6},
	"claude-sonnet-4-6": {InputPerToken: 3.0 / 1e6, OutputPerToken: 15.0 / 1e6},
	"claude-haiku-4-5":  {InputPerToken: 1.0 / 1e6, OutputPerToken: 5.0 / 1e6},
	// Claude 3.5 (retired; kept for historical sessions)
	"claude-sonnet-3-5": {InputPerToken: 3.0 / 1e6, OutputPerToken: 15.0 / 1e6},
	// Codex / OpenAI (gpt-5.6-sol and -terra retire 2026-12-23)
	"gpt-5.6-sol":   {InputPerToken: 5.0 / 1e6, OutputPerToken: 30.0 / 1e6},
	"gpt-5.6-terra": {InputPerToken: 2.0 / 1e6, OutputPerToken: 12.0 / 1e6},
	"gpt-5.5":       {InputPerToken: 1.25 / 1e6, OutputPerToken: 10.0 / 1e6},
	"o3":            {InputPerToken: 2.0 / 1e6, OutputPerToken: 8.0 / 1e6},
	"o4-mini":       {InputPerToken: 1.10 / 1e6, OutputPerToken: 4.40 / 1e6},
	// Fallback aliases (current-generation rates)
	"claude": {InputPerToken: 2.0 / 1e6, OutputPerToken: 10.0 / 1e6}, // default to Sonnet pricing
	"fable":  {InputPerToken: 8.0 / 1e6, OutputPerToken: 40.0 / 1e6},
	"sonnet": {InputPerToken: 2.0 / 1e6, OutputPerToken: 10.0 / 1e6},
	"opus":   {InputPerToken: 4.0 / 1e6, OutputPerToken: 20.0 / 1e6},
	"haiku":  {InputPerToken: 0.10 / 1e6, OutputPerToken: 0.50 / 1e6},
}
