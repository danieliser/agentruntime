package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
)

// ClaudeSteerBoundary recognizes native completion races and explicit streaming
// aborts. It never treats authentication/API errors as an interrupted turn.
func ClaudeSteerBoundary(raw []byte) bool {
	var result struct {
		Type              string          `json:"type"`
		Subtype           string          `json:"subtype"`
		IsError           bool            `json:"is_error"`
		TerminalReason    string          `json:"terminal_reason"`
		PermissionDenials json.RawMessage `json:"permission_denials"`
		SafetyStops       *int            `json:"safety_stops"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Type != "result" {
		return false
	}
	if !result.IsError && result.Subtype == "success" {
		return true
	}
	if !result.IsError || result.Subtype != "error_during_execution" {
		return false
	}
	if result.TerminalReason == "aborted_streaming" {
		return true
	}
	// Tool cancellation can use user-rejection wording after our interrupt.
	// Require explicit absence of permission denials. SDKResultError does not
	// declare safety_stops; honor it when present without requiring that
	// undocumented extension. The transport separately requires a successful
	// active-turn interrupt+replacement write.
	if result.TerminalReason != "aborted_tools" || (result.SafetyStops != nil && *result.SafetyStops != 0) {
		return false
	}
	var denials []json.RawMessage
	return json.Unmarshal(result.PermissionDenials, &denials) == nil && denials != nil && len(denials) == 0
}

// A complete interrupt+replacement write must succeed before stdout may claim
// its superseded boundary. Failed or partial writes never authorize a keepalive.
func (transport *StreamTransport) beginSteerWrite(kind InputKind) func(bool) {
	done := make(chan struct{})
	transport.mu.Lock()
	transport.steerWriteDone = done
	transport.mu.Unlock()
	return func(success bool) {
		transport.mu.Lock()
		if success {
			if kind == InputSteer && transport.claudeTurnActive {
				transport.pendingSteerBoundaries++
			}
			transport.claudeTurnActive = true
		}
		transport.steerWriteDone = nil
		close(done)
		transport.mu.Unlock()
	}
}
func (transport *StreamTransport) supersededBySteer(raw []byte, eventType string) bool {
	if transport.adapter.Provider() != ProviderClaude || (eventType != "turn.completed" && eventType != "turn.failed") {
		return false
	}
	transport.mu.RLock()
	writing := transport.steerWriteDone
	transport.mu.RUnlock()
	if writing != nil {
		select {
		case <-writing:
		case <-transport.done:
			return false
		}
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	superseded := transport.pendingSteerBoundaries > 0 && ClaudeSteerBoundary(raw)
	if transport.pendingSteerBoundaries > 0 {
		transport.pendingSteerBoundaries--
	}
	transport.claudeTurnActive = superseded
	return superseded
}
func (transport *StreamTransport) writeSteerMessages(ctx context.Context, op string, messages [][]byte, kind InputKind) (err error) {
	select {
	case transport.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-transport.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	transport.mu.RLock()
	closed := transport.closed
	transport.mu.RUnlock()
	if closed {
		return newError(CodeInvalidState, op, "native input delivery is closed or uncertain", nil)
	}
	// A native pipe can block inside Write even after its context expires.
	// Closing stdin aborts that write; delivery is then unknown and this
	// transport must not accept another input. Join the callback before return.
	var finish func(bool)
	if transport.adapter.Provider() == ProviderClaude && (kind == InputPrompt || kind == InputSteer) {
		finish = transport.beginSteerWrite(kind)
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		transport.retireInput()
	})
	defer func() {
		cancelledWrite := !stop()
		if cancelledWrite {
			<-stopped
		}
		if contextErr := ctx.Err(); contextErr != nil {
			if !cancelledWrite {
				transport.retireInput()
			}
			err = contextErr
		}
		// Publish a steer boundary only after the final delivery result is known.
		if finish != nil {
			finish(err == nil)
		}
	}()
	return transport.writeMessagesLocked(ctx, op, messages)
}

// retireInput fails closed on unknown delivery. Never resend any part of a
// failed input, even when a queued Send passed its initial state check.
func (transport *StreamTransport) retireInput() {
	transport.mu.Lock()
	transport.closed = true
	transport.mu.Unlock()
	if transport.process.Stdin != nil {
		if err := transport.process.Stdin.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			transport.mu.Lock()
			transport.readErr = errors.Join(transport.readErr, err)
			transport.mu.Unlock()
		}
	}
}
