package api

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

const approvalEventTimeout = 5 * time.Second

// approvalEvent is the payload of every approval.* event. Each phase sets
// only its own fields; the provider's full request stays in its
// control.approval.request event.
type approvalEvent struct {
	RequestID json.RawMessage `json:"request_id"`
	Method    string          `json:"method"`
	Provider  string          `json:"provider"`

	// requested (expired repeats the clock it expired on)
	RequestedAt *time.Time                      `json:"requested_at,omitempty"`
	ExpiresAt   *time.Time                      `json:"expires_at,omitempty"`
	Timeout     string                          `json:"timeout,omitempty"`
	CanAccept   *bool                           `json:"can_accept,omitempty"`
	Warning     string                          `json:"warning,omitempty"`
	Summary     *nativeprotocol.ApprovalSummary `json:"summary,omitempty"`

	// resolved and expired
	Decision  string `json:"decision,omitempty"`
	DecidedBy string `json:"decided_by,omitempty"` // "client" or "agentd"
	Actor     string `json:"actor,omitempty"`

	// expired and cancelled
	Reason           string `json:"reason,omitempty"`
	ProviderNotified *bool  `json:"provider_notified,omitempty"`
}

func requestedApprovalEvent(provider nativeprotocol.Provider, p nativeprotocol.PendingApproval) approvalEvent {
	summary := nativeprotocol.SummarizeApproval(provider, p)
	canAccept := p.CanAccept
	requestedAt, expiresAt := p.RequestedAt, p.ExpiresAt
	return approvalEvent{
		RequestID: p.RequestID, Method: p.Method, Provider: string(provider),
		RequestedAt: &requestedAt, ExpiresAt: &expiresAt, Timeout: p.Timeout,
		CanAccept: &canAccept, Warning: p.Warning, Summary: &summary,
	}
}

// recordApproval appends approval.requested for p (a no-op if it exists) and
// then the given outcome, so an outcome never precedes its request in the
// stream. A nil outcome records the request only.
func recordApproval(ctx context.Context, broker *eventstream.Broker, sessionID string, generation int64, provider nativeprotocol.Provider, p nativeprotocol.PendingApproval, phase string, outcome *approvalEvent, at time.Time) error {
	if broker == nil {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	requestedAt := p.RequestedAt
	if requestedAt.IsZero() {
		requestedAt = at
	}
	requested, err := json.Marshal(requestedApprovalEvent(provider, p))
	if err != nil {
		return durable.NewError(durable.CodeInvalidArgument, "record_approval", "encode approval request", err)
	}
	if _, _, err := broker.IngestApproval(ctx, eventstream.ApprovalParams{
		SessionID: sessionID, Generation: generation, RequestID: p.RequestID,
		Phase: eventstream.ApprovalRequested, Timestamp: requestedAt, Payload: requested,
	}); err != nil {
		return err
	}
	if outcome == nil {
		return nil
	}
	outcome.RequestID, outcome.Method, outcome.Provider = p.RequestID, p.Method, string(provider)
	body, err := json.Marshal(outcome)
	if err != nil {
		return durable.NewError(durable.CodeInvalidArgument, "record_approval", "encode approval outcome", err)
	}
	_, _, err = broker.IngestApproval(ctx, eventstream.ApprovalParams{
		SessionID: sessionID, Generation: generation, RequestID: p.RequestID,
		Phase: phase, Timestamp: at, Payload: body,
	})
	return err
}

// approvalOutcomeRecorder returns the transport observer that makes expiries
// and cancellations durable. Failures are logged: the provider side effect
// (the decline, or the provider being gone) has already happened.
func approvalOutcomeRecorder(broker *eventstream.Broker, sessionID string, generation int64, provider nativeprotocol.Provider) func(nativeprotocol.ApprovalOutcome) {
	return func(o nativeprotocol.ApprovalOutcome) {
		event := approvalEvent{Reason: o.Reason}
		if o.Phase == nativeprotocol.ApprovalPhaseExpired {
			notified := o.ProviderNotified
			expiresAt := o.Approval.ExpiresAt
			event.Decision, event.DecidedBy, event.ProviderNotified = "decline", "agentd", &notified
			event.ExpiresAt, event.Timeout = &expiresAt, o.Approval.Timeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), approvalEventTimeout)
		defer cancel()
		if err := recordApproval(ctx, broker, sessionID, generation, provider, o.Approval, o.Phase, &event, o.At); err != nil {
			log.Printf("[session %s] approval %s %s event not recorded: %v", sessionID, string(o.Approval.RequestID), o.Phase, err)
		}
	}
}
