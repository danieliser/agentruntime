package nativeprotocol

import "encoding/json"

// Codex's pinned tool-consent request is an empty form, not a data or auth
// elicitation. Metadata alone cannot grant permission to accept arbitrary input.
func isEmptyCodexToolConsent(raw json.RawMessage) bool {
	var params struct {
		Mode string `json:"mode"`
		Meta struct {
			Kind string `json:"codex_approval_kind"`
		} `json:"_meta"`
		Schema struct {
			Type       string          `json:"type"`
			Properties json.RawMessage `json:"properties"`
			Required   json.RawMessage `json:"required"`
		} `json:"requestedSchema"`
	}
	if json.Unmarshal(raw, &params) != nil || params.Mode != "form" || params.Meta.Kind != "mcp_tool_call" || params.Schema.Type != "object" {
		return false
	}
	var properties map[string]json.RawMessage
	if json.Unmarshal(params.Schema.Properties, &properties) != nil || properties == nil || len(properties) != 0 {
		return false
	}
	if len(params.Schema.Required) != 0 {
		var required []json.RawMessage
		if json.Unmarshal(params.Schema.Required, &required) != nil || required == nil || len(required) != 0 {
			return false
		}
	}
	return true
}

// approvalResponse encodes a decision. A decline or cancel needs only the
// request ID and method, so a restored request can still be declined.
func (tr *StreamTransport) approvalResponse(p PendingApproval, decision string) ([]byte, error) {
	const op = "encode_approval_response"
	var message any
	if tr.adapter.Provider() == ProviderClaude {
		body := map[string]any{"behavior": "deny", "message": "Human declined the tool request"}
		if decision == "accept" {
			var req struct {
				Input json.RawMessage `json:"input"`
			}
			if json.Unmarshal(p.Params, &req) != nil {
				return nil, newError(CodeInvalidState, op, "invalid tool request", nil)
			}
			body = map[string]any{"behavior": "allow", "updatedInput": req.Input}
		}
		message = map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": p.RequestID, "response": body}}
	} else if p.Method == "mcpServer/elicitation/request" {
		result := map[string]any{"action": decision}
		if decision == "accept" {
			result["content"] = map[string]any{}
		}
		message = map[string]any{"id": p.RequestID, "result": result}
	} else if p.Method == "item/permissions/requestApproval" {
		message = map[string]any{"id": p.RequestID, "error": map[string]any{"code": -32000, "message": "Permission request declined"}}
	} else if p.Method == CodexQuestionMethod {
		// Codex treats an empty answer set as the user giving no answer.
		message = map[string]any{"id": p.RequestID, "result": map[string]any{"answers": map[string]any{}}}
	} else {
		message = map[string]any{"id": p.RequestID, "result": map[string]any{"decision": decision}}
	}
	return json.Marshal(message)
}
