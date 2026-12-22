package eventstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// Approval lifecycle phases. Each is appended at most once per provider
// request and generation as event type "approval.<phase>"; a request has at
// most one of the terminal phases resolved, expired and cancelled.
const (
	ApprovalRequested = "requested"
	ApprovalResolved  = "resolved"
	ApprovalExpired   = "expired"
	ApprovalCancelled = "cancelled"
)

// Question lifecycle phases, appended as "question.<phase>" for requests that
// ask the user a question, beside that request's approval.* events. A
// question has at most one of answered, expired and cancelled.
const (
	QuestionRequested = "requested"
	QuestionAnswered  = "answered"
	QuestionExpired   = "expired"
	QuestionCancelled = "cancelled"
)

// Event families.
const (
	FamilyApproval = "approval"
	FamilyQuestion = "question"
)

var familyOutcomes = map[string][]string{
	FamilyApproval: {ApprovalResolved, ApprovalExpired, ApprovalCancelled},
	FamilyQuestion: {QuestionAnswered, QuestionExpired, QuestionCancelled},
}

// ApprovalParams describes one AgentD approval or question lifecycle event.
// Payload is the complete, already bounded event body.
type ApprovalParams struct {
	// Family is "approval" (the default when empty) or "question".
	Family     string
	SessionID  string
	Generation int64
	RequestID  json.RawMessage
	Phase      string
	Timestamp  time.Time
	Payload    json.RawMessage
}

// IngestApproval appends a lifecycle event through the session's sequence
// allocator. It is idempotent by family, request and phase: a repeat returns
// the first event unchanged with created false, and so does any terminal phase
// once the request already has an outcome in that family.
func (broker *Broker) IngestApproval(ctx context.Context, params ApprovalParams) (durable.Event, bool, error) {
	const op = "ingest_approval_event"
	if broker == nil || broker.store == nil {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidState, op, "durable store is required", nil)
	}
	family := params.Family
	if family == "" {
		family = FamilyApproval
	}
	outcomes, knownFamily := familyOutcomes[family]
	key := nativeprotocol.ApprovalKey(params.RequestID)
	known := knownFamily && (params.Phase == ApprovalRequested || slices.Contains(outcomes, params.Phase))
	if params.SessionID == "" || params.Generation < 1 || params.Timestamp.IsZero() || key == "" || !known || len(params.Payload) == 0 || !json.Valid(params.Payload) {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidArgument, op, "session, generation, timestamp, request ID, known family and phase, and JSON payload are required", nil)
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	candidates := []string{params.Phase}
	if params.Phase != ApprovalRequested {
		candidates = outcomes
	}
	for _, phase := range candidates {
		existing, err := broker.store.GetEventByID(ctx, requestEventID(family, params.SessionID, params.Generation, key, phase))
		if err == nil {
			return existing, false, nil
		}
		if !durable.IsCode(err, durable.CodeNotFound) {
			return durable.Event{}, false, err
		}
	}
	payload, err := broker.storedBytes(params.SessionID, params.Payload)
	if err != nil {
		return durable.Event{}, false, err
	}
	result, err := broker.store.AppendEvent(ctx, durable.AppendEventParams{
		SchemaVersion: SchemaVersion, EventID: requestEventID(family, params.SessionID, params.Generation, key, params.Phase),
		SessionID: params.SessionID, Generation: params.Generation, Timestamp: params.Timestamp,
		Type: family + "." + params.Phase, Stream: durable.StreamControl,
		Payload: payload, Raw: payload,
	})
	if err != nil {
		return durable.Event{}, false, err
	}
	if result.Created {
		if broker.afterCommit != nil {
			if err := broker.afterCommit(result.Event); err != nil {
				return durable.Event{}, false, err
			}
		}
		broker.publishLocked(state, result.Event)
	}
	return result.Event, result.Created, nil
}

// ApprovalOutcome returns the terminal approval event of one request in a
// generation, if it has one.
func (broker *Broker) ApprovalOutcome(ctx context.Context, sessionID string, generation int64, requestID json.RawMessage) (durable.Event, bool, error) {
	return broker.RequestOutcome(ctx, FamilyApproval, sessionID, generation, requestID)
}

// RequestOutcome returns the terminal event of one request in a family and
// generation, if it has one.
func (broker *Broker) RequestOutcome(ctx context.Context, family, sessionID string, generation int64, requestID json.RawMessage) (durable.Event, bool, error) {
	key := nativeprotocol.ApprovalKey(requestID)
	outcomes, ok := familyOutcomes[family]
	if broker == nil || broker.store == nil || key == "" || !ok {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidArgument, "approval_outcome", "durable store, family and request ID are required", nil)
	}
	for _, phase := range outcomes {
		event, err := broker.store.GetEventByID(ctx, requestEventID(family, sessionID, generation, key, phase))
		if err == nil {
			return event, true, nil
		}
		if !durable.IsCode(err, durable.CodeNotFound) {
			return durable.Event{}, false, err
		}
	}
	return durable.Event{}, false, nil
}

// requestEventID keeps the 2.6.7 identity of approval events; questions use
// their family name in the same slot.
func requestEventID(family, sessionID string, generation int64, key, phase string) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00%s\x00%s\x00%s", sessionID, generation, family, key, phase)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}
