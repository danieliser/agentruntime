package api

import (
	"context"
	"encoding/json"
	"errors"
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
	// Kind is "approval" or "question"; a question also has question.* events.
	Kind string `json:"kind,omitempty"`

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
	// DeliveryUnknown marks a client decision that left the pending set but
	// whose delivery to the provider AgentD cannot prove.
	DeliveryUnknown bool `json:"delivery_unknown,omitempty"`

	// expired and cancelled
	Reason           string `json:"reason,omitempty"`
	ProviderNotified *bool  `json:"provider_notified,omitempty"`
}

// questionEvent is the payload of every question.* event.
type questionEvent struct {
	RequestID json.RawMessage `json:"request_id"`
	Method    string          `json:"method"`
	Provider  string          `json:"provider"`

	// requested (expired repeats the clock it expired on)
	RequestedAt *time.Time                `json:"requested_at,omitempty"`
	ExpiresAt   *time.Time                `json:"expires_at,omitempty"`
	Timeout     string                    `json:"timeout,omitempty"`
	Questions   []nativeprotocol.Question `json:"questions,omitempty"`
	Truncated   bool                      `json:"truncated,omitempty"`

	// answered: decision is "answer", "decline" or "cancel"; expired: "decline".
	Decision        string              `json:"decision,omitempty"`
	DecidedBy       string              `json:"decided_by,omitempty"`
	Actor           string              `json:"actor,omitempty"`
	Answers         map[string][]string `json:"answers,omitempty"`
	DeliveryUnknown bool                `json:"delivery_unknown,omitempty"`

	// expired and cancelled
	Reason           string `json:"reason,omitempty"`
	ProviderNotified *bool  `json:"provider_notified,omitempty"`
}

// requestOutcome is how a request ended, in approval-family terms: phase is
// resolved, expired or cancelled. Answers are already bounded.
type requestOutcome struct {
	Phase            string
	Decision         string
	DecidedBy        string
	Actor            string
	Reason           string
	ProviderNotified *bool
	DeliveryUnknown  bool
	Answers          map[string][]string
	AnswersTruncated bool
}

var questionPhase = map[string]string{
	eventstream.ApprovalResolved:  eventstream.QuestionAnswered,
	eventstream.ApprovalExpired:   eventstream.QuestionExpired,
	eventstream.ApprovalCancelled: eventstream.QuestionCancelled,
}

func requestedApprovalEvent(provider nativeprotocol.Provider, p nativeprotocol.PendingApproval) approvalEvent {
	summary := nativeprotocol.SummarizeApproval(provider, p)
	canAccept := p.CanAccept
	requestedAt, expiresAt := p.RequestedAt, p.ExpiresAt
	return approvalEvent{
		RequestID: p.RequestID, Method: p.Method, Provider: string(provider), Kind: p.Kind,
		RequestedAt: &requestedAt, ExpiresAt: &expiresAt, Timeout: p.Timeout,
		CanAccept: &canAccept, Warning: p.Warning, Summary: &summary,
	}
}

func requestedQuestionEvent(provider nativeprotocol.Provider, p nativeprotocol.PendingApproval) questionEvent {
	summary := nativeprotocol.SummarizeQuestions(provider, p)
	requestedAt, expiresAt := p.RequestedAt, p.ExpiresAt
	return questionEvent{
		RequestID: p.RequestID, Method: p.Method, Provider: string(provider),
		RequestedAt: &requestedAt, ExpiresAt: &expiresAt, Timeout: p.Timeout,
		Questions: summary.Questions, Truncated: summary.Truncated,
	}
}

// recordApproval appends approval.requested for p (a no-op if it exists), and
// question.requested when p is a question, then the given outcome in each
// family, so an outcome never precedes its request in the stream. A nil
// outcome records the request only.
func recordApproval(ctx context.Context, broker *eventstream.Broker, sessionID string, generation int64, provider nativeprotocol.Provider, p nativeprotocol.PendingApproval, outcome *requestOutcome, at time.Time) error {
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
	ingest := func(family, phase string, timestamp time.Time, body any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return durable.NewError(durable.CodeInvalidArgument, "record_approval", "encode "+family+" event", err)
		}
		_, _, err = broker.IngestApproval(ctx, eventstream.ApprovalParams{
			Family: family, SessionID: sessionID, Generation: generation, RequestID: p.RequestID,
			Phase: phase, Timestamp: timestamp, Payload: raw,
		})
		return err
	}
	if err := ingest(eventstream.FamilyApproval, eventstream.ApprovalRequested, requestedAt, requestedApprovalEvent(provider, p)); err != nil {
		return err
	}
	if p.IsQuestion() {
		if err := ingest(eventstream.FamilyQuestion, eventstream.QuestionRequested, requestedAt, requestedQuestionEvent(provider, p)); err != nil {
			return err
		}
	}
	if outcome == nil {
		return nil
	}
	event := approvalEvent{
		RequestID: p.RequestID, Method: p.Method, Provider: string(provider), Kind: p.Kind,
		Decision: outcome.Decision, DecidedBy: outcome.DecidedBy, Actor: outcome.Actor, DeliveryUnknown: outcome.DeliveryUnknown,
		Reason: outcome.Reason, ProviderNotified: outcome.ProviderNotified,
	}
	question := questionEvent{
		RequestID: p.RequestID, Method: p.Method, Provider: string(provider),
		Decision: outcome.Decision, DecidedBy: outcome.DecidedBy, Actor: outcome.Actor, DeliveryUnknown: outcome.DeliveryUnknown,
		Answers: outcome.Answers, Truncated: outcome.AnswersTruncated,
		Reason: outcome.Reason, ProviderNotified: outcome.ProviderNotified,
	}
	if outcome.Phase == eventstream.ApprovalExpired {
		expiresAt := p.ExpiresAt
		event.ExpiresAt, event.Timeout = &expiresAt, p.Timeout
		question.ExpiresAt, question.Timeout = &expiresAt, p.Timeout
	}
	if outcome.Phase == eventstream.ApprovalResolved && outcome.Decision == "answer" {
		// approval.resolved keeps the 2.6.7 decision vocabulary.
		event.Decision = "accept"
	}
	err := ingest(eventstream.FamilyApproval, outcome.Phase, at, event)
	if p.IsQuestion() {
		err = errors.Join(err, ingest(eventstream.FamilyQuestion, questionPhase[outcome.Phase], at, question))
	}
	return err
}

// approvalOutcomeRecorder returns the transport observer that makes expiries
// and cancellations durable. Failures are logged: the provider side effect
// (the decline, or the provider being gone) has already happened.
func approvalOutcomeRecorder(broker *eventstream.Broker, sessionID string, generation int64, provider nativeprotocol.Provider) func(nativeprotocol.ApprovalOutcome) {
	return func(o nativeprotocol.ApprovalOutcome) {
		outcome := requestOutcome{Phase: o.Phase, Reason: o.Reason}
		if o.Phase == nativeprotocol.ApprovalPhaseExpired {
			notified := o.ProviderNotified
			outcome.Decision, outcome.DecidedBy, outcome.ProviderNotified = "decline", "agentd", &notified
		}
		ctx, cancel := context.WithTimeout(context.Background(), approvalEventTimeout)
		defer cancel()
		if err := recordApproval(ctx, broker, sessionID, generation, provider, o.Approval, &outcome, o.At); err != nil {
			log.Printf("[session %s] approval %s %s event not recorded: %v", sessionID, string(o.Approval.RequestID), o.Phase, err)
		}
	}
}
