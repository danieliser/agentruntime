package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
	"github.com/gin-gonic/gin"
)

// requestDecision is one client response to a pending approval or question,
// sent through decideRequest. The approvals and questions routes differ only
// in how they build it.
type requestDecision struct {
	op        string
	family    string // eventstream.FamilyApproval or FamilyQuestion
	requestID json.RawMessage
	// command is the durable control payload; equal commands are retries.
	command any
	// outcome is recorded once the response reached the provider.
	outcome requestOutcome
	// check refuses a response the request cannot take, before anything is
	// committed.
	check func(nativeprotocol.PendingApproval) error
	send  func(context.Context, nativeprotocol.ApprovalTransport) error
	// answers, when set, gives the bounded answers for the question events.
	answers func(nativeprotocol.PendingApproval) (map[string][]string, bool)
}

func controlKeyFor(family string, id json.RawMessage) string {
	if family == eventstream.FamilyQuestion {
		return fmt.Sprintf("question:%x", sha256.Sum256(id))
	}
	return approvalControlKey(id)
}

// decideRequest commits intent, claims the request in the transport, writes
// the response and records the outcome. Every path that took the request out
// of the pending set records exactly one terminal event, including the ones
// where delivery is unknown; a response that lost a race with expiry is
// refused as expired.
func (s *Server) decideRequest(c *gin.Context, d requestDecision) {
	active := s.nativeSession(c.Param("id"))
	if active == nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, d.op, "native transport unavailable", nil))
		return
	}
	transport, ok := active.transport.(nativeprotocol.ApprovalTransport)
	if !ok {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, d.op, "approval transport unavailable", nil))
		return
	}
	active.controlMu.Lock()
	defer active.controlMu.Unlock()
	ctx := c.Request.Context()
	control, err := s.nativeControlParamsContext(ctx, c.Param("id"), controlKeyFor(d.family, d.requestID), d.family, d.command)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	probe, err := s.eventBroker.ProbeControl(ctx, control)
	if err != nil {
		// A decision whose delivery is unknown, or a different decision, may
		// already have ended the request; say how it ended if it did.
		if endedErr := s.refuseEndedRequest(ctx, control, d.family, d.requestID); endedErr != nil {
			err = endedErr
		}
		writeDurableError(c, err)
		return
	}
	if probe.AlreadyDispatched {
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true, "idempotent": true}})
		return
	}
	if err := s.refuseEndedRequest(ctx, control, d.family, d.requestID); err != nil {
		writeDurableError(c, err)
		return
	}
	request, state := lookupRequest(transport, d.requestID)
	switch state {
	case nativeprotocol.RequestExpiring:
		writeDurableError(c, s.expiredRefusal(ctx, control, d.family, request))
		return
	case nativeprotocol.RequestAbsent:
		// The expiry or a withdrawal may have ended it since the first check.
		if err := s.refuseEndedRequest(ctx, control, d.family, d.requestID); err != nil {
			writeDurableError(c, err)
			return
		}
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, d.op, "request is not pending in this session", nil))
		return
	}
	if d.check != nil {
		if err := d.check(request); err != nil {
			writeDurableError(c, err)
			return
		}
	}
	if d.answers != nil {
		d.outcome.Answers, d.outcome.AnswersTruncated = d.answers(request)
	}
	begin, err := s.eventBroker.BeginControl(ctx, control)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	if begin.AlreadyDispatched {
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true, "idempotent": true}})
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := d.send(sendCtx, transport); err != nil {
		var native *nativeprotocol.Error
		switch {
		case nativeprotocol.RequestClaimed(err):
			// The transport took the request out of its pending set, so
			// nothing else will end it: whatever failed after the claim, this
			// decision records its only outcome.
			d.outcome.DeliveryUnknown = true
			s.recordDecision(control, request, d.outcome)
			writeDurableError(c, durable.NewError(durable.CodeIndeterminate, d.op, "delivery unknown; do not replay", err))
		case errors.As(err, &native) && native.Code == nativeprotocol.CodeExpired:
			// Expiry claimed it between the check and the claim; nothing was written.
			writeDurableError(c, s.expiredRefusal(ctx, control, d.family, request))
		case errors.As(err, &native):
			// Refused before the claim: the request stays as it was, and its
			// expiry or the session's end still records its outcome.
			if endedErr := s.refuseEndedRequest(ctx, control, d.family, d.requestID); endedErr != nil {
				writeDurableError(c, endedErr)
				return
			}
			// An encode failure is invalid_state too: nothing was sent.
			code := durable.CodeInvalidState
			if native.Code == nativeprotocol.CodeInvalidArgument {
				code = durable.CodeInvalidArgument
			}
			writeDurableError(c, durable.NewError(code, d.op, native.Message, nil))
		default:
			// A transport that does not say whether it claimed the request:
			// assume it did, so the request cannot be left without an outcome.
			d.outcome.DeliveryUnknown = true
			s.recordDecision(control, request, d.outcome)
			writeDurableError(c, durable.NewError(durable.CodeIndeterminate, d.op, "delivery unknown; do not replay", err))
		}
		return
	}
	if _, err := s.eventBroker.CompleteControl(sendCtx, control); err != nil {
		d.outcome.DeliveryUnknown = true
		s.recordDecision(control, request, d.outcome)
		writeDurableError(c, durable.NewError(durable.CodeIndeterminate, d.op, "sent without durable delivery proof", err))
		return
	}
	// control.<kind>.dispatched is the delivery proof; the lifecycle event is
	// its view, so a failure to record it does not fail the decision.
	s.recordDecision(control, request, d.outcome)
	c.JSON(http.StatusAccepted, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true}})
}

// recordDecision records a client decision's terminal events on its own
// deadline: the request already left the pending set, so a client that
// disconnects or a spent request context must not leave it without an outcome.
func (s *Server) recordDecision(control eventstream.ControlParams, p nativeprotocol.PendingApproval, outcome requestOutcome) {
	ctx, cancel := context.WithTimeout(context.Background(), approvalEventTimeout)
	defer cancel()
	outcome.Phase, outcome.DecidedBy = eventstream.ApprovalResolved, "client"
	stored, err := s.durableStore.GetSession(ctx, control.SessionID)
	if err == nil {
		err = recordApproval(ctx, s.eventBroker, control.SessionID, control.Generation, nativeprotocol.Provider(stored.Agent), p, &outcome, time.Now().UTC())
	}
	if err != nil {
		log.Printf("[session %s] request %s resolved event not recorded: %v", control.SessionID, string(p.RequestID), err)
	}
}

// lookupRequest finds a request in the transport, telling a request whose
// clock ran out (AgentD is declining it) from one that is gone.
func lookupRequest(transport nativeprotocol.ApprovalTransport, id json.RawMessage) (nativeprotocol.PendingApproval, nativeprotocol.RequestState) {
	if lookup, ok := transport.(nativeprotocol.RequestLookup); ok {
		return lookup.LookupRequest(id)
	}
	key := nativeprotocol.ApprovalKey(id)
	for _, p := range transport.PendingApprovals() {
		if nativeprotocol.ApprovalKey(p.RequestID) == key {
			if !time.Now().Before(p.ExpiresAt) {
				return p, nativeprotocol.RequestExpiring
			}
			return p, nativeprotocol.RequestPending
		}
	}
	return nativeprotocol.PendingApproval{}, nativeprotocol.RequestAbsent
}

// expiredRefusal refuses a response to a request whose clock ran out. Once
// the expiry's outcome is stored it says whether the decline was delivered.
func (s *Server) expiredRefusal(ctx context.Context, control eventstream.ControlParams, family string, p nativeprotocol.PendingApproval) error {
	if err := s.refuseEndedRequest(ctx, control, family, p.RequestID); err != nil {
		return err
	}
	code, noun, missing := durable.CodeApprovalExpired, "approval", "decision"
	if family == eventstream.FamilyQuestion {
		code, noun, missing = durable.CodeQuestionExpired, "question", "answer"
	}
	return durable.NewError(code, "decide_request", fmt.Sprintf("%s expired at %s after %s with no %s; AgentD is sending the provider a decline",
		noun, p.ExpiresAt.UTC().Format(time.RFC3339), p.Timeout, missing), nil)
}

// refuseEndedRequest explains why a request AgentD already ended cannot be
// decided: it expired (and was declined), was cancelled, or was decided. A
// question falls back to its approval events, which every request has.
func (s *Server) refuseEndedRequest(ctx context.Context, control eventstream.ControlParams, family string, requestID json.RawMessage) error {
	const op = "decide_request"
	event, ended, err := s.eventBroker.RequestOutcome(ctx, family, control.SessionID, control.Generation, requestID)
	if err == nil && !ended && family == eventstream.FamilyQuestion {
		family = eventstream.FamilyApproval
		event, ended, err = s.eventBroker.RequestOutcome(ctx, family, control.SessionID, control.Generation, requestID)
	}
	if err != nil || !ended {
		return err
	}
	var outcome approvalEvent
	_ = json.Unmarshal(event.Payload, &outcome)
	noun, code, missing, verb := "approval", durable.CodeApprovalExpired, "decision", "resolved"
	if family == eventstream.FamilyQuestion {
		noun, code, missing, verb = "question", durable.CodeQuestionExpired, "answer", "answered"
	}
	switch event.Type {
	case family + ".expired":
		delivered := "the provider received a decline"
		if outcome.ProviderNotified != nil && !*outcome.ProviderNotified {
			delivered = "the decline could not be delivered and the provider was stopped"
		}
		when := ""
		if outcome.ExpiresAt != nil {
			when = " at " + outcome.ExpiresAt.UTC().Format(time.RFC3339)
		}
		return durable.NewError(code, op, fmt.Sprintf("%s expired%s after %s with no %s; %s", noun, when, outcome.Timeout, missing, delivered), nil)
	case family + ".cancelled":
		return durable.NewError(durable.CodeInvalidState, op, fmt.Sprintf("%s was cancelled (%s); there is nothing to decide", noun, outcome.Reason), nil)
	default:
		if outcome.DeliveryUnknown {
			return durable.NewError(durable.CodeIndeterminate, op, fmt.Sprintf("a %s (%s) was sent but its delivery is unknown; do not replay", missing, outcome.Decision), nil)
		}
		return durable.NewError(durable.CodeInvalidState, op, fmt.Sprintf("%s was already %s (%s)", noun, verb, outcome.Decision), nil)
	}
}
