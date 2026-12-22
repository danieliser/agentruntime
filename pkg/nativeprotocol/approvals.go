package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"
)

// DefaultApprovalTimeout is how long a provider approval stays pending when
// neither the daemon nor the session chooses another value.
const DefaultApprovalTimeout = 5 * time.Minute

// PendingApproval is live provider authority, never reconstructed from history.
type PendingApproval struct {
	RequestID   json.RawMessage `json:"request_id"`
	Method      string          `json:"method"`
	Params      json.RawMessage `json:"params"`
	RequestedAt time.Time       `json:"requested_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
	// Timeout is the approval timeout in force when the request arrived.
	Timeout   string `json:"timeout"`
	CanAccept bool   `json:"can_accept"`
	Warning   string `json:"warning,omitempty"`
}

// Approval phases AgentD itself ends a pending approval with. A client
// decision is reported by the API layer, which knows who sent it.
const (
	ApprovalPhaseExpired   = "expired"
	ApprovalPhaseCancelled = "cancelled"
)

// ApprovalOutcome reports that a pending approval ended without a client
// decision: it expired (reason "timeout"), the provider withdrew it
// ("provider_withdrew"), or the provider process ended ("session_ended").
type ApprovalOutcome struct {
	Approval PendingApproval
	Phase    string
	Reason   string
	// ProviderNotified is true for an expiry whose decline reached the
	// provider's stdin. A false expiry also closes the transport.
	ProviderNotified bool
	At               time.Time
}
type ApprovalTransport interface {
	PendingApprovals() []PendingApproval
	DecideApproval(context.Context, json.RawMessage, string) error
}

func approvalKey(id json.RawMessage) string {
	var text string
	if json.Unmarshal(id, &text) == nil && text != "" && len(text) <= 256 {
		return "s:" + text
	}
	n, err := strconv.ParseInt(string(id), 10, 64)
	if err == nil && n >= 0 {
		return "n:" + strconv.FormatInt(n, 10)
	}
	return ""
}
func ValidApprovalRequestID(id json.RawMessage) bool { return approvalKey(id) != "" }

// ApprovalKey is the canonical form of a provider request ID: equal for the
// same string or non-negative integer however it was encoded, "" if invalid.
func ApprovalKey(id json.RawMessage) string { return approvalKey(id) }

// ConfigureApprovals sets how long new approvals stay pending and who is told
// when one ends without a client decision. Call it before Start. A
// non-positive timeout keeps DefaultApprovalTimeout. The observer runs outside
// transport locks and must not call back into the transport.
func (tr *StreamTransport) ConfigureApprovals(timeout time.Duration, observer func(ApprovalOutcome)) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.approvalTimeout = timeout
	tr.approvalObserver = observer
}

func (tr *StreamTransport) reportApproval(outcome ApprovalOutcome) {
	tr.mu.RLock()
	observer := tr.approvalObserver
	tr.mu.RUnlock()
	if observer != nil {
		if outcome.At.IsZero() {
			outcome.At = time.Now().UTC()
		}
		observer(outcome)
	}
}

// observeApproval registers a provider approval request and returns it when it
// is new. A provider withdrawal of a pending request removes it and returns
// the cancellation; nothing is written to the provider for it. Both travel on
// the record that caused them, so they are stored after that record.
func (tr *StreamTransport) observeApproval(raw []byte) (*PendingApproval, *ApprovalOutcome) {
	var env struct {
		ID        json.RawMessage `json:"id"`
		Method    string          `json:"method"`
		Params    json.RawMessage `json:"params"`
		Type      string          `json:"type"`
		RequestID json.RawMessage `json:"request_id"`
		Request   json.RawMessage `json:"request"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil, nil
	}
	if withdrawn := tr.withdrawnApproval(env.Type, env.Method, env.RequestID, env.Params); withdrawn != "" {
		tr.mu.Lock()
		p, ok := tr.approvals[withdrawn]
		if ok {
			delete(tr.approvals, withdrawn)
		}
		tr.mu.Unlock()
		if !ok {
			return nil, nil
		}
		return nil, &ApprovalOutcome{Approval: p, Phase: ApprovalPhaseCancelled, Reason: "provider_withdrew", At: time.Now().UTC()}
	}
	tr.mu.RLock()
	timeout := tr.approvalTimeout
	tr.mu.RUnlock()
	if timeout <= 0 {
		timeout = DefaultApprovalTimeout
	}
	now := time.Now().UTC()
	p := PendingApproval{RequestID: env.ID, Method: env.Method, Params: env.Params, RequestedAt: now, ExpiresAt: now.Add(timeout), Timeout: timeout.String()}
	if tr.adapter.Provider() == ProviderClaude {
		if env.Type != "control_request" {
			return nil, nil
		}
		var req struct {
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(env.Request, &req) != nil || req.Subtype != "can_use_tool" {
			return nil, nil
		}
		p.RequestID = env.RequestID
		p.Method = "can_use_tool"
		p.Params = env.Request
		p.CanAccept = true
	} else {
		if env.Method != "item/commandExecution/requestApproval" && env.Method != "item/fileChange/requestApproval" && env.Method != "mcpServer/elicitation/request" && env.Method != "item/permissions/requestApproval" {
			return nil, nil
		}
		p.CanAccept = env.Method == "item/commandExecution/requestApproval" || env.Method == "item/fileChange/requestApproval" ||
			(env.Method == "mcpServer/elicitation/request" && isEmptyCodexToolConsent(env.Params))
	}
	if adapter, ok := tr.adapter.(interface{ approvalWarning(string) string }); ok {
		p.Warning = adapter.approvalWarning(env.Method)
	}
	key := approvalKey(p.RequestID)
	if key == "" {
		return nil, nil
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.approvals == nil {
		tr.approvals = make(map[string]PendingApproval)
	}
	if _, exists := tr.approvals[key]; exists {
		return nil, nil
	}
	tr.approvals[key] = p
	return &p, nil
}

// withdrawnApproval returns the key of a request the provider no longer needs
// answered: Claude control_cancel_request, Codex serverRequest/resolved.
func (tr *StreamTransport) withdrawnApproval(kind, method string, requestID, params json.RawMessage) string {
	if tr.adapter.Provider() == ProviderClaude {
		if kind == "control_cancel_request" {
			return approvalKey(requestID)
		}
		return ""
	}
	if method != "serverRequest/resolved" {
		return ""
	}
	var resolved struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &resolved) != nil {
		return ""
	}
	return approvalKey(resolved.RequestID)
}

// CancelPendingApprovals reports every approval still pending as cancelled
// with reason "session_ended" and forgets it. The owner calls it once the
// provider process is gone and its records are stored; nothing can answer
// those requests any more.
func (tr *StreamTransport) CancelPendingApprovals() {
	tr.mu.Lock()
	ended := make([]PendingApproval, 0, len(tr.approvals))
	for key, p := range tr.approvals {
		ended = append(ended, p)
		delete(tr.approvals, key)
	}
	tr.mu.Unlock()
	sort.Slice(ended, func(i, j int) bool { return string(ended[i].RequestID) < string(ended[j].RequestID) })
	for _, p := range ended {
		tr.reportApproval(ApprovalOutcome{Approval: p, Phase: ApprovalPhaseCancelled, Reason: "session_ended"})
	}
}
func (tr *StreamTransport) PendingApprovals() []PendingApproval {
	tr.expireApprovals(time.Now())
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]PendingApproval, 0, len(tr.approvals))
	if tr.closed {
		return out
	}
	for _, p := range tr.approvals {
		if time.Now().Before(p.ExpiresAt) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return string(out[i].RequestID) < string(out[j].RequestID) })
	return out
}
func (tr *StreamTransport) DecideApproval(ctx context.Context, id json.RawMessage, decision string) error {
	const op = "decide_native_approval"
	if decision != "accept" && decision != "decline" && decision != "cancel" {
		return newError(CodeInvalidArgument, op, "invalid approval decision", nil)
	}
	key := approvalKey(id)
	if key == "" {
		return newError(CodeInvalidArgument, op, "invalid approval request ID", nil)
	}
	tr.mu.Lock()
	p, ok := tr.approvals[key]
	if !ok || tr.closed || !time.Now().Before(p.ExpiresAt) {
		tr.mu.Unlock()
		return newError(CodeInvalidState, op, "approval is not pending", nil)
	}
	if decision == "accept" && !p.CanAccept {
		tr.mu.Unlock()
		return newError(CodeInvalidArgument, op, "approval input is unsupported", nil)
	}
	raw, err := tr.approvalResponse(p, decision)
	if err != nil {
		tr.mu.Unlock()
		return err
	}

	// Claim before writing. Unknown delivery is not replayed as fresh consent.
	delete(tr.approvals, key)
	tr.mu.Unlock()
	return tr.writeMessages(ctx, op, [][]byte{raw})
}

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

func (tr *StreamTransport) approvalResponse(p PendingApproval, decision string) ([]byte, error) {
	const op = "encode_approval_response"
	var message any
	if tr.adapter.Provider() == ProviderClaude {
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(p.Params, &req) != nil {
			return nil, newError(CodeInvalidState, op, "invalid tool request", nil)
		}
		body := map[string]any{"behavior": "deny", "message": "Human declined the tool request"}
		if decision == "accept" {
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
	} else {
		message = map[string]any{"id": p.RequestID, "result": map[string]any{"decision": decision}}
	}
	return json.Marshal(message)
}

// Claim expired requests before I/O, exactly as for human decisions. A failed
// decline terminates the transport instead of restoring consent or hanging.
func (tr *StreamTransport) expireApprovals(now time.Time) {
	tr.mu.Lock()
	if tr.closed {
		tr.mu.Unlock()
		return
	}
	expired := []PendingApproval{}
	for key, p := range tr.approvals {
		if !now.Before(p.ExpiresAt) {
			expired = append(expired, p)
			delete(tr.approvals, key)
		}
	}
	tr.mu.Unlock()
	sort.Slice(expired, func(i, j int) bool { return string(expired[i].RequestID) < string(expired[j].RequestID) })
	for i, p := range expired {
		raw, err := tr.approvalResponse(p, "decline")
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			// Closing stdin/process on the deadline unblocks a pipe write even
			// when the provider has stopped reading. Wait for that callback if it ran.
			stopped := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				defer close(stopped)
				if closeErr := tr.Close(); closeErr != nil {
					tr.mu.Lock()
					tr.readErr = errors.Join(tr.readErr, closeErr)
					tr.mu.Unlock()
				}
			})
			err = tr.writeMessages(ctx, "expire_approval", [][]byte{raw})
			if !stop() {
				<-stopped
			}
			cancel()
		}
		tr.reportApproval(ApprovalOutcome{Approval: p, Phase: ApprovalPhaseExpired, Reason: "timeout", ProviderNotified: err == nil, At: now.UTC()})
		if err != nil {
			tr.mu.Lock()
			tr.readErr = errors.Join(tr.readErr, err)
			tr.mu.Unlock()
			if closeErr := tr.Close(); closeErr != nil {
				tr.mu.Lock()
				tr.readErr = errors.Join(tr.readErr, closeErr)
				tr.mu.Unlock()
			}
			// The transport is closed; the rest expired without a decline.
			for _, rest := range expired[i+1:] {
				tr.reportApproval(ApprovalOutcome{Approval: rest, Phase: ApprovalPhaseExpired, Reason: "timeout", At: now.UTC()})
			}
			return
		}
	}
}

func (tr *StreamTransport) approvalExpirationLoop() {
	defer tr.approvalWorkers.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			tr.expireApprovals(now)
		case <-tr.approvalStop:
			return
		}
	}
}
