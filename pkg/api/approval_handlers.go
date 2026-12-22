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
	"net/http"
	"strings"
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
	pending, ok := s.listPendingRequests(c, "pending_approvals")
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "approvals": pending}})
}

// listPendingRequests returns the requests a client can still decide,
// questions included, leaving out any AgentD already ended or answered: a
// reattached provider replays requests that already ended.
func (s *Server) listPendingRequests(c *gin.Context, op string) ([]nativeprotocol.PendingApproval, bool) {
	active := s.nativeSession(c.Param("id"))
	if active == nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, op, "native transport unavailable", nil))
		return nil, false
	}
	transport, ok := active.transport.(nativeprotocol.ApprovalTransport)
	if !ok {
		writeDurableError(c, durable.NewError(durable.CodeInvalidState, op, "approval transport unavailable", nil))
		return nil, false
	}
	pending := make([]nativeprotocol.PendingApproval, 0)
	for _, p := range transport.PendingApprovals() {
		decided, err := s.requestDecided(c.Request.Context(), c.Param("id"), p)
		if err != nil {
			writeDurableError(c, err)
			return nil, false
		}
		if !decided {
			pending = append(pending, p)
		}
	}
	return pending, true
}

// requestDecided reports whether a client response to p was already
// committed (through either route) or AgentD recorded its outcome.
func (s *Server) requestDecided(ctx context.Context, sessionID string, p nativeprotocol.PendingApproval) (bool, error) {
	families := []string{eventstream.FamilyApproval}
	if p.IsQuestion() {
		families = append(families, eventstream.FamilyQuestion)
	}
	for _, family := range families {
		params, err := s.nativeControlParamsContext(ctx, sessionID, controlKeyFor(family, p.RequestID), family, struct {
			RequestID json.RawMessage `json:"request_id"`
			Decision  string          `json:"decision"`
		}{p.RequestID, "accept"})
		if err != nil {
			return false, err
		}
		probe, err := s.eventBroker.ProbeControl(ctx, params)
		if durable.IsCode(err, durable.CodeImmutableConflict) || durable.IsCode(err, durable.CodeIndeterminate) || probe.AlreadyDispatched {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if _, ended, err := s.eventBroker.RequestOutcome(ctx, family, params.SessionID, params.Generation, p.RequestID); err != nil || ended {
			return ended, err
		}
	}
	return false, nil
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
	if err := validateActor(op, req.Actor); err != nil {
		writeDurableError(c, err)
		return
	}
	s.decideRequest(c, requestDecision{
		op: op, family: eventstream.FamilyApproval, requestID: req.RequestID,
		command: struct {
			RequestID json.RawMessage `json:"request_id"`
			Decision  string          `json:"decision"`
		}{req.RequestID, req.Decision},
		outcome: requestOutcome{Decision: req.Decision, Actor: req.Actor},
		check: func(p nativeprotocol.PendingApproval) error {
			if req.Decision == "accept" && !p.CanAccept {
				return durable.NewError(durable.CodeInvalidArgument, op, "approval input unsupported", nil)
			}
			return nil
		},
		send: func(ctx context.Context, transport nativeprotocol.ApprovalTransport) error {
			return transport.DecideApproval(ctx, req.RequestID, req.Decision)
		},
	})
}

func validateActor(op, actor string) error {
	if len(actor) > maxApprovalActorBytes || !utf8.ValidString(actor) || strings.ContainsFunc(actor, unicode.IsControl) {
		return durable.NewError(durable.CodeInvalidArgument, op, "actor must be printable text of at most 128 bytes", nil)
	}
	return nil
}

func approvalControlKey(id json.RawMessage) string {
	return fmt.Sprintf("approval:%x", sha256.Sum256(id))
}
