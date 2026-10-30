package schema

// ProviderEgressEndpoints are the provider API hosts AgentD keeps reachable
// for each native agent when a session runs behind an egress proxy. Callers
// never list these hosts; they are the single source for execution-policy
// validation, provider-permission proxy allowlists and capabilities.
var ProviderEgressEndpoints = map[string][]string{
	"claude": {"api.anthropic.com"},
	"codex":  {"auth.openai.com", "chatgpt.com"},
}
