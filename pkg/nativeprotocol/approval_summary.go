package nativeprotocol

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// maxApprovalSummaryField bounds each copied string in an approval summary.
	maxApprovalSummaryField = 512
	maxApprovalSummaryKeys  = 32
)

// ApprovalSummary is the bounded part of a provider approval request that
// AgentD repeats in its own events. It copies only these named string fields,
// each at most 512 bytes, and the names (never the values) of a Claude tool's
// other input fields. The provider's full request stays in its own
// control.approval.request event.
type ApprovalSummary struct {
	ToolName    string   `json:"tool_name,omitempty"`
	ToolUseID   string   `json:"tool_use_id,omitempty"`
	ItemID      string   `json:"item_id,omitempty"`
	Command     string   `json:"command,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	FilePath    string   `json:"file_path,omitempty"`
	Description string   `json:"description,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	ServerName  string   `json:"server_name,omitempty"`
	Message     string   `json:"message,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	InputKeys   []string `json:"input_keys,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
}

// SummarizeApproval extracts the bounded summary of one pending approval.
func SummarizeApproval(provider Provider, p PendingApproval) ApprovalSummary {
	var summary ApprovalSummary
	clip := func(value string) string {
		if len(value) <= maxApprovalSummaryField {
			return value
		}
		summary.Truncated = true
		cut := maxApprovalSummaryField
		for cut > 0 && !utf8.RuneStart(value[cut]) {
			cut--
		}
		return value[:cut]
	}
	if provider == ProviderClaude {
		var req struct {
			ToolName  string                     `json:"tool_name"`
			ToolUseID string                     `json:"tool_use_id"`
			Input     map[string]json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(p.Params, &req)
		summary.ToolName, summary.ToolUseID = clip(req.ToolName), clip(req.ToolUseID)
		summary.Command = clip(rawString(req.Input["command"]))
		summary.Description = clip(rawString(req.Input["description"]))
		summary.FilePath = clip(firstString(rawString(req.Input["file_path"]), rawString(req.Input["path"]), rawString(req.Input["notebook_path"])))
		keys := make([]string, 0, len(req.Input))
		for key := range req.Input {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if len(keys) > maxApprovalSummaryKeys {
			keys, summary.Truncated = keys[:maxApprovalSummaryKeys], true
		}
		for i := range keys {
			keys[i] = clip(keys[i])
		}
		if len(keys) > 0 {
			summary.InputKeys = keys
		}
		return summary
	}
	var params struct {
		ItemID     string          `json:"itemId"`
		Command    json.RawMessage `json:"command"`
		Cwd        string          `json:"cwd"`
		Reason     string          `json:"reason"`
		ServerName string          `json:"serverName"`
		Message    string          `json:"message"`
		Mode       string          `json:"mode"`
		GrantRoot  string          `json:"grantRoot"`
	}
	_ = json.Unmarshal(p.Params, &params)
	summary.ItemID = clip(params.ItemID)
	summary.Command = clip(commandText(params.Command))
	summary.Cwd = clip(params.Cwd)
	summary.Reason = clip(params.Reason)
	summary.ServerName = clip(params.ServerName)
	summary.Message = clip(params.Message)
	summary.Mode = clip(params.Mode)
	summary.FilePath = clip(params.GrantRoot)
	return summary
}

func rawString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

// commandText accepts Codex's string command and the older argv form.
func commandText(raw json.RawMessage) string {
	if text := rawString(raw); text != "" {
		return text
	}
	var argv []string
	if json.Unmarshal(raw, &argv) == nil {
		return strings.Join(argv, " ")
	}
	return ""
}

func firstString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
