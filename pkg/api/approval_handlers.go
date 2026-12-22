package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
	"github.com/gin-gonic/gin"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type v1ApprovalDecision struct {
	RequestID      json.RawMessage `json:"request_id"`
	Decision       string          `json:"decision"`
	IdempotencyKey string          `json:"idempotency_key"`
	// Actor optionally names who decided, for the approval.resolved event.
	Actor string `json:"actor,omitempty"`
}

const maxApprovalActorBytes = 128

func (s *Server) handleV1PendingApprovals(c *gin.Context) {
	active := s.nativeSession(c.Param("id"))
	if active == nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, "pending_approvals", "native transport unavailable", nil))
		return
	}
	transport, ok := active.transport.(nativeprotocol.ApprovalTransport)
	if !ok {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, "pending_approvals", "approval transport unavailable", nil))
		return
	}
	pending := make([]nativeprotocol.PendingApproval, 0)
	for _, p := range transport.PendingApprovals() {
		params, err := s.nativeControlParamsContext(c.Request.Context(), c.Param("id"), approvalControlKey(p.RequestID), "approval", struct {
			RequestID json.RawMessage `json:"request_id"`
			Decision  string          `json:"decision"`
		}{p.RequestID, "accept"})
		if err != nil {
			writeDurableError(c, err)
			return
		}
		probe, err := s.eventBroker.ProbeControl(c.Request.Context(), params)
		if durable.IsCode(err, durable.CodeImmutableConflict) || durable.IsCode(err, durable.CodeIndeterminate) || probe.AlreadyDispatched {
			continue
		}
		if err != nil {
			writeDurableError(c, err)
			return
		}
		// A reattached provider replays requests that already ended.
		if _, ended, err := s.eventBroker.ApprovalOutcome(c.Request.Context(), params.SessionID, params.Generation, p.RequestID); err != nil {
			writeDurableError(c, err)
			return
		} else if ended {
			continue
		}
		pending = append(pending, p)
	}

	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "approvals": pending}})
}
func (s *Server) handleV1ApprovalDecision(c *gin.Context) {
	const op = "decide_v1_approval"
	var req v1ApprovalDecision
	if err := c.ShouldBindJSON(&req); err != nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "invalid approval body", err))
		return
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" || len(req.IdempotencyKey) > 256 || !nativeprotocol.ValidApprovalRequestID(req.RequestID) || len(req.RequestID) > 512 || (req.Decision != "accept" && req.Decision != "decline" && req.Decision != "cancel") {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "exact request_id, decision and idempotency_key required", nil))
		return
	}
	if len(req.Actor) > maxApprovalActorBytes || !utf8.ValidString(req.Actor) || strings.ContainsFunc(req.Actor, unicode.IsControl) {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "actor must be printable text of at most 128 bytes", nil))
		return
	}
	active := s.nativeSession(c.Param("id"))
	if active == nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, op, "native transport unavailable", nil))
		return
	}
	transport, ok := active.transport.(nativeprotocol.ApprovalTransport)
	if !ok {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, op, "approval transport unavailable", nil))
		return
	}
	active.controlMu.Lock()
	defer active.controlMu.Unlock()
	control, err := s.nativeControlParamsContext(c.Request.Context(), c.Param("id"), approvalControlKey(req.RequestID), "approval", struct {
		RequestID json.RawMessage `json:"request_id"`
		Decision  string          `json:"decision"`
	}{req.RequestID, req.Decision})
	if err != nil {
		writeDurableError(c, err)
		return
	}
	probe, err := s.eventBroker.ProbeControl(c.Request.Context(), control)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	if probe.AlreadyDispatched {
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true, "idempotent": true}})
		return
	}
	if err := s.refuseEndedApproval(c.Request.Context(), control, req.RequestID); err != nil {
		writeDurableError(c, err)
		return
	}
	pending := false
	var approval nativeprotocol.PendingApproval
	for _, p := range transport.PendingApprovals() {
		if string(p.RequestID) == string(req.RequestID) && time.Now().Before(p.ExpiresAt) {
			pending = true
			approval = p
			if req.Decision == "accept" && !p.CanAccept {
				writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "approval input unsupported", nil))
				return
			}
			break
		}
	}
	if !pending {
		// The expiry may have happened between the two checks.
		if err := s.refuseEndedApproval(c.Request.Context(), control, req.RequestID); err != nil {
			writeDurableError(c, err)
			return
		}
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, op, "request is not pending in this session", nil))
		return
	}
	begin, err := s.eventBroker.BeginControl(c.Request.Context(), control)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	if begin.AlreadyDispatched {
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true, "idempotent": true}})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	if err := transport.DecideApproval(ctx, req.RequestID, req.Decision); err != nil {
		writeDurableError(c, durable.NewError(durable.CodeIndeterminate, op, "approval delivery unknown; do not replay", err))
		return
	}
	if _, err := s.eventBroker.CompleteControl(ctx, control); err != nil {
		writeDurableError(c, durable.NewError(durable.CodeIndeterminate, op, "approval sent without durable delivery proof", err))
		return
	}
	// control.approval.dispatched is the delivery proof; approval.resolved is
	// the lifecycle view of it, so a failure here does not fail the decision.
	// It gets its own deadline: the decision already reached the provider and
	// left the pending map, so a client that disconnects or a request context
	// that is nearly spent must not leave approval.requested without an outcome.
	recCtx, recCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recCancel()
	if stored, err := s.durableStore.GetSession(recCtx, control.SessionID); err != nil {
		log.Printf("[session %s] approval %s resolved event not recorded: %v", control.SessionID, string(req.RequestID), err)
	} else if err := recordApproval(recCtx, s.eventBroker, control.SessionID, control.Generation, nativeprotocol.Provider(stored.Agent), approval,
		eventstream.ApprovalResolved, &approvalEvent{Decision: req.Decision, DecidedBy: "client", Actor: req.Actor}, time.Now().UTC()); err != nil {
		log.Printf("[session %s] approval %s resolved event not recorded: %v", control.SessionID, string(req.RequestID), err)
	}
	c.JSON(http.StatusAccepted, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "accepted": true}})
}

// refuseEndedApproval explains why a request AgentD already ended cannot be
// decided: it expired (and was declined) or was cancelled.
func (s *Server) refuseEndedApproval(ctx context.Context, control eventstream.ControlParams, requestID json.RawMessage) error {
	const op = "decide_v1_approval"
	event, ended, err := s.eventBroker.ApprovalOutcome(ctx, control.SessionID, control.Generation, requestID)
	if err != nil || !ended {
		return err
	}
	var outcome approvalEvent
	_ = json.Unmarshal(event.Payload, &outcome)
	switch event.Type {
	case "approval.expired":
		delivered := "the provider received a decline"
		if outcome.ProviderNotified != nil && !*outcome.ProviderNotified {
			delivered = "the decline could not be delivered and the provider was stopped"
		}
		when := ""
		if outcome.ExpiresAt != nil {
			when = " at " + outcome.ExpiresAt.UTC().Format(time.RFC3339)
		}
		return durable.NewError(durable.CodeApprovalExpired, op, fmt.Sprintf("approval expired%s after %s with no decision; %s", when, outcome.Timeout, delivered), nil)
	case "approval.cancelled":
		return durable.NewError(durable.CodeInvalidState, op, fmt.Sprintf("approval was cancelled (%s); there is nothing to decide", outcome.Reason), nil)
	default:
		return durable.NewError(durable.CodeInvalidState, op, fmt.Sprintf("approval was already resolved (%s)", outcome.Decision), nil)
	}
}

func approvalControlKey(id json.RawMessage) string {
	return fmt.Sprintf("approval:%x", sha256.Sum256(id))
}
