package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/danieliser/agentruntime/pkg/materialize"
)

// ClaudeAgent builds commands for Claude Code CLI.
type ClaudeAgent struct{}

func (a *ClaudeAgent) Name() string { return "claude" }

func (a *ClaudeAgent) BuildCmd(prompt string, cfg AgentConfig) ([]string, error) {
	if !cfg.Interactive && !cfg.NativeStream && prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	cmd := []string{"claude"}
	if cfg.IsolateConfig {
		cmd = append(cmd, materialize.RestrictedLocalClaudeArgs(cfg.PermissionMode)...)
	} else if cfg.EnforcePolicy {
		permissionMode := cfg.PermissionMode
		if permissionMode == "" {
			permissionMode = "dontAsk"
		}
		cmd = append(cmd,
			"--permission-mode", permissionMode,
			"--tools", strings.Join(cfg.AllowedTools, ","),
			"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--disable-slash-commands", "--safe-mode",
		)
	} else if cfg.PermissionMode != "" {
		cmd = append(cmd, "--permission-mode", cfg.PermissionMode)
	} else {
		cmd = append(cmd, "--dangerously-skip-permissions")
	}

	if cfg.EnforceToolPolicy {
		if cfg.ToolInventory != nil {
			cmd = append(cmd, "--tools", strings.Join(*cfg.ToolInventory, ","))
		}
		if len(cfg.DeniedTools) > 0 {
			cmd = append(cmd, "--disallowedTools", strings.Join(cfg.DeniedTools, ","))
		}
		cmd = append(cmd, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands", "--safe-mode")
	}

	if cfg.IsolateConfig {
		// The restricted transport flags come from the same builder as qualification.
	} else if cfg.NativeStream {
		cmd = append(cmd,
			"--output-format", "stream-json",
			"--input-format", "stream-json",
			// Ask rules still require consent in bypassPermissions mode. Route
			// them to the existing native control_request approval transport.
			"--permission-prompt-tool", "stdio",
			"--verbose", "--include-partial-messages", "--forward-subagent-text",
		)
		cmd = append(cmd, "--ide")
	} else if !cfg.Interactive {
		cmd = append(cmd, "-p", prompt)
		cmd = append(cmd, "--output-format", "stream-json", "--verbose")
	} else {
		cmd = append(cmd, "--output-format", "stream-json", "--verbose")
	}

	if cfg.Model != "" {
		cmd = append(cmd, "--model", cfg.Model)
	}
	if cfg.MaxTokens > 0 {
		cmd = append(cmd, "--max-turns", fmt.Sprintf("%d", cfg.MaxTokens))
	}
	if len(cfg.JSONSchema) > 0 {
		cmd = append(cmd, "--json-schema", string(cfg.JSONSchema))
	}
	resumeSessionID := cfg.ResumeSessionID
	if resumeSessionID == "" && !cfg.NativeStream {
		resumeSessionID = cfg.SessionID
	}
	if resumeSessionID != "" {
		cmd = append(cmd, "--resume", resumeSessionID)
	} else if cfg.NativeStream && cfg.SessionID != "" {
		cmd = append(cmd, "--session-id", claudeProviderSessionID(cfg.SessionID))
	}
	if !cfg.EnforcePolicy && !cfg.EnforceToolPolicy {
		for _, tool := range cfg.AllowedTools {
			cmd = append(cmd, "--allowedTools", tool)
		}
	}
	if cfg.Effort != "" {
		cmd = append(cmd, "--effort", cfg.Effort)
	}
	if !cfg.IsolateConfig && cfg.Fast {
		// Fast mode has no CLI flag — it's a settings key (see pkg/modelcatalog).
		cmd = append(cmd, "--settings", `{"fastMode":true}`)
	}

	return cmd, nil
}

// ParseOutput scans Claude Code NDJSON output (--output-format stream-json) for
// the result line. A result line has {"type":"result",...} with a "result" field
// containing the summary text and "subtype" indicating success or error.
func (a *ClaudeAgent) ParseOutput(output []byte) (*AgentResult, bool) {
	if len(output) == 0 {
		return nil, false
	}

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var parsed map[string]any
		if err := json.Unmarshal(line, &parsed); err != nil {
			continue
		}

		if parsed["type"] != "result" {
			continue
		}

		result := &AgentResult{
			Metadata: make(map[string]any),
		}

		if summary, ok := parsed["result"].(string); ok {
			result.Summary = summary
		}

		// subtype: "success" → exit 0, anything else → exit 1
		if subtype, ok := parsed["subtype"].(string); ok {
			if subtype != "success" {
				result.ExitCode = 1
			}
			result.Metadata["subtype"] = subtype
		}

		if cost, ok := parsed["cost_usd"]; ok {
			result.Metadata["cost_usd"] = cost
		}
		if dur, ok := parsed["duration_ms"]; ok {
			result.Metadata["duration_ms"] = dur
		}

		return result, true
	}

	return nil, false
}
