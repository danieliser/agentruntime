package eventstream

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// RecordedRequest is what AgentD stored about one approval or question in a
// generation: its approval.requested event, whether each family already has
// an outcome, and the decisions whose delivery to the provider was proven.
type RecordedRequest struct {
	RequestID   json.RawMessage
	RequestedAt time.Time
	// Requested is the approval.requested payload.
	Requested     json.RawMessage
	Question      bool
	ApprovalEnded bool
	// ApprovalPhase is the phase of the approval outcome, when there is one.
	ApprovalPhase string
	QuestionEnded bool
	// Dispatched holds the command of each control.approval.dispatched or
	// control.question.dispatched event for this request.
	Dispatched []DispatchedControl
}

// DispatchedControl is a decision AgentD proved it wrote to the provider.
type DispatchedControl struct {
	Kind    string
	Command json.RawMessage
	At      time.Time
}

// Open reports whether some family still lacks an outcome.
func (r RecordedRequest) Open() bool {
	return !r.ApprovalEnded || (r.Question && !r.QuestionEnded)
}

const historyPageSize = 500

// RecordedRequests scans a session's events for the requests of one
// generation, in the order they were requested, and reports whether that
// generation already has its terminal event (after which nothing may be
// recorded for it). It reads every event of the session, so callers use it
// once per generation (recovery), not per request.
func (broker *Broker) RecordedRequests(ctx context.Context, sessionID string, generation int64) ([]RecordedRequest, bool, error) {
	if broker == nil || broker.store == nil {
		return nil, false, durable.NewError(durable.CodeInvalidState, "recorded_requests", "durable store is required", nil)
	}
	byKey := map[string]*RecordedRequest{}
	var order []string
	entry := func(id json.RawMessage) *RecordedRequest {
		key := nativeprotocol.ApprovalKey(id)
		if key == "" {
			return nil
		}
		r := byKey[key]
		if r == nil {
			r = &RecordedRequest{RequestID: append(json.RawMessage(nil), id...)}
			byKey[key] = r
			order = append(order, key)
		}
		return r
	}
	after := int64(0)
	terminal := false
	for {
		page, err := broker.store.ListEvents(ctx, durable.EventQuery{SessionID: sessionID, AfterSequence: after, Limit: historyPageSize})
		if err != nil {
			return nil, false, err
		}
		for _, event := range page.Events {
			after = event.Sequence
			if event.Generation != generation {
				continue
			}
			if event.Stream == durable.StreamTerminal {
				terminal = true
			}
			family, phase, ok := strings.Cut(event.Type, ".")
			switch {
			case ok && (family == FamilyApproval || family == FamilyQuestion):
				var body struct {
					RequestID json.RawMessage `json:"request_id"`
				}
				if json.Unmarshal(event.Payload, &body) != nil {
					continue
				}
				r := entry(body.RequestID)
				if r == nil {
					continue
				}
				switch {
				case family == FamilyApproval && phase == ApprovalRequested:
					r.Requested, r.RequestedAt = append(json.RawMessage(nil), event.Payload...), event.Timestamp
				case family == FamilyQuestion && phase == QuestionRequested:
					r.Question = true
				case family == FamilyApproval:
					r.ApprovalEnded, r.ApprovalPhase = true, phase
				default:
					r.QuestionEnded = true
				}
			case event.Type == "control.approval.dispatched" || event.Type == "control.question.dispatched":
				var body struct {
					Kind    string          `json:"kind"`
					Command json.RawMessage `json:"command"`
				}
				if json.Unmarshal(event.Payload, &body) != nil {
					continue
				}
				var command struct {
					RequestID json.RawMessage `json:"request_id"`
				}
				if json.Unmarshal(body.Command, &command) != nil {
					continue
				}
				if r := entry(command.RequestID); r != nil {
					r.Dispatched = append(r.Dispatched, DispatchedControl{Kind: body.Kind, Command: body.Command, At: event.Timestamp})
				}
			}
		}
		if !page.HasMore || len(page.Events) == 0 {
			break
		}
	}
	out := make([]RecordedRequest, 0, len(order))
	for _, key := range order {
		if r := byKey[key]; len(r.Requested) > 0 {
			out = append(out, *r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RequestedAt.Before(out[j].RequestedAt) })
	return out, terminal, nil
}
