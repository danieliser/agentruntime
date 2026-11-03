package api

import (
	"fmt"
	"unicode"

	"github.com/danieliser/agentruntime/pkg/durable"
)

// Exact inventory controls deliberately exclude permission-rule expressions.
// Arbitrary Codex tool names have no qualified inventory API: reject, never ignore.
func validateProviderToolPolicy(request *SessionRequest, runtimeName string) error {
	p := request.ProviderPermissions
	if p.AllowedTools == nil && len(p.DeniedTools) == 0 {
		return nil
	}
	reject := func(message string) error {
		return durable.NewError(durable.CodeExecutionPolicyUnsupported, "provider_tool_policy", message, nil)
	}
	if p.Mode != "restricted" || runtimeName != "docker" || request.Agent != "claude" {
		return reject("allowed_tools and denied_tools require restricted Docker Claude")
	}
	if len(request.MCPServers) > 0 || (request.Claude != nil && (len(request.Claude.McpJSON) > 0 || len(request.Claude.AllowedTools) > 0)) {
		return reject("exact tool policy cannot be combined with MCP servers or Claude preapproval rules")
	}
	validate := func(names []string) error {
		if len(names) > 128 {
			return reject("tool lists accept at most 128 exact names")
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if name == "" || len(name) > 128 || name == "default" || seen[name] {
				return reject("tool lists require unique non-empty exact built-in names")
			}
			for _, r := range name {
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
					return reject(fmt.Sprintf("invalid exact tool name %q", name))
				}
			}
			seen[name] = true
		}
		return nil
	}
	if p.AllowedTools != nil {
		if err := validate(*p.AllowedTools); err != nil {
			return err
		}
	}
	return validate(p.DeniedTools)
}
