package eventstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

var approvalOutcomePhases = []string{ApprovalResolved, ApprovalExpired, ApprovalCancelled}

// ApprovalParams describes one AgentD approval lifecycle event. Payload is the
// complete, already bounded event body.
type ApprovalParams struct {
	SessionID  string
	Generation int64
	RequestID  json.RawMessage
	Phase      string
	Timestamp  time.Time
	Payload    json.RawMessage
}

// IngestApproval appends an approval lifecycle event through the session's
// sequence allocator. It is idempotent by request and phase: a repeat returns
// the first event unchanged with created false, and so does any terminal phase
// once the request already has an outcome.
func (broker *Broker) IngestApproval(ctx context.Context, params ApprovalParams) (durable.Event, bool, error) {
	const op = "ingest_approval_event"
	if broker == nil || broker.store == nil {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidState, op, "durable store is required", nil)
	}
	key := nativeprotocol.ApprovalKey(params.RequestID)
	known := params.Phase == ApprovalRequested
	for _, phase := range approvalOutcomePhases {
		known = known || params.Phase == phase
	}
	if params.SessionID == "" || params.Generation < 1 || params.Timestamp.IsZero() || key == "" || !known || len(params.Payload) == 0 || !json.Valid(params.Payload) {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidArgument, op, "session, generation, timestamp, request ID, known phase and JSON payload are required", nil)
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	candidates := []string{params.Phase}
	if params.Phase != ApprovalRequested {
		candidates = approvalOutcomePhases
	}
	for _, phase := range candidates {
		existing, err := broker.store.GetEventByID(ctx, approvalEventID(params.SessionID, params.Generation, key, phase))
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
		SchemaVersion: SchemaVersion, EventID: approvalEventID(params.SessionID, params.Generation, key, params.Phase),
		SessionID: params.SessionID, Generation: params.Generation, Timestamp: params.Timestamp,
		Type: "approval." + params.Phase, Stream: durable.StreamControl,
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
	key := nativeprotocol.ApprovalKey(requestID)
	if broker == nil || broker.store == nil || key == "" {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidArgument, "approval_outcome", "durable store and request ID are required", nil)
	}
	for _, phase := range approvalOutcomePhases {
		event, err := broker.store.GetEventByID(ctx, approvalEventID(sessionID, generation, key, phase))
		if err == nil {
			return event, true, nil
		}
		if !durable.IsCode(err, durable.CodeNotFound) {
			return durable.Event{}, false, err
		}
	}
	return durable.Event{}, false, nil
}

func approvalEventID(sessionID string, generation int64, key, phase string) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00approval\x00%s\x00%s", sessionID, generation, key, phase)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}
