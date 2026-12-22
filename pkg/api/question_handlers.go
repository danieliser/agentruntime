package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
	"github.com/gin-gonic/gin"
)

// v1PendingQuestion is one listed question request.
type v1PendingQuestion struct {
	RequestID   json.RawMessage           `json:"request_id"`
	Method      string                    `json:"method"`
	RequestedAt time.Time                 `json:"requested_at"`
	ExpiresAt   time.Time                 `json:"expires_at"`
	Timeout     string                    `json:"timeout"`
	Questions   []nativeprotocol.Question `json:"questions"`
}

// v1QuestionAnswer answers a question, or declines or cancels it. Exactly one
// of answers and decision is set.
type v1QuestionAnswer struct {
	RequestID      json.RawMessage     `json:"request_id"`
	IdempotencyKey string              `json:"idempotency_key"`
	Answers        map[string][]string `json:"answers,omitempty"`
	Decision       string              `json:"decision,omitempty"`
	Actor          string              `json:"actor,omitempty"`
}

func (s *Server) handleV1PendingQuestions(c *gin.Context) {
	pending, ok := s.listPendingRequests(c, "pending_questions")
	if !ok {
		return
	}
	provider, err := s.sessionProvider(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeDurableError(c, err)
		return
	}
	questions := make([]v1PendingQuestion, 0)
	for _, p := range pending {
		if !p.IsQuestion() {
			continue
		}
		parsed, err := nativeprotocol.ParseQuestions(provider, p)
		if err != nil {
			// A malformed request can still be declined; list it without questions.
			parsed = []nativeprotocol.Question{}
		}
		questions = append(questions, v1PendingQuestion{
			RequestID: p.RequestID, Method: p.Method, RequestedAt: p.RequestedAt,
			ExpiresAt: p.ExpiresAt, Timeout: p.Timeout, Questions: parsed,
		})
	}
	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": gin.H{"session_id": c.Param("id"), "questions": questions}})
}

func (s *Server) handleV1QuestionAnswer(c *gin.Context) {
	const op = "answer_v1_question"
	var req v1QuestionAnswer
	if err := c.ShouldBindJSON(&req); err != nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "invalid question answer body", err))
		return
	}
	answering := len(req.Answers) > 0
	if strings.TrimSpace(req.IdempotencyKey) == "" || len(req.IdempotencyKey) > 256 || !nativeprotocol.ValidApprovalRequestID(req.RequestID) || len(req.RequestID) > 512 ||
		answering == (req.Decision != "") || (!answering && req.Decision != "decline" && req.Decision != "cancel") {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, op, "exact request_id, idempotency_key and either answers or decision (decline or cancel) required", nil))
		return
	}
	if err := validateActor(op, req.Actor); err != nil {
		writeDurableError(c, err)
		return
	}
	provider, err := s.sessionProvider(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeDurableError(c, err)
		return
	}
	decision := req.Decision
	command := struct {
		RequestID json.RawMessage `json:"request_id"`
		Decision  string          `json:"decision"`
		// AnswersSHA256 identifies the answers without storing them in the
		// control record; secret answers never reach AgentD's events.
		AnswersSHA256 string `json:"answers_sha256,omitempty"`
	}{RequestID: req.RequestID, Decision: decision}
	if answering {
		decision = "answer"
		encoded, _ := json.Marshal(req.Answers) // map keys marshal sorted
		digest := sha256.Sum256(encoded)
		command.Decision, command.AnswersSHA256 = decision, "sha256:"+hex.EncodeToString(digest[:])
	}
	outcome := requestOutcome{Decision: decision, Actor: req.Actor}
	s.decideRequest(c, requestDecision{
		op: op, family: eventstream.FamilyQuestion, requestID: req.RequestID, command: command, outcome: outcome,
		check: func(p nativeprotocol.PendingApproval) error {
			if !p.IsQuestion() {
				return durable.NewError(durable.CodeInvalidArgument, op, "request is not a question; decide it through the approvals route", nil)
			}
			if !answering {
				return nil
			}
			questions, err := nativeprotocol.ParseQuestions(provider, p)
			if err == nil {
				err = nativeprotocol.ValidateAnswers(questions, req.Answers)
			}
			if err != nil {
				return durable.NewError(durable.CodeInvalidArgument, op, nativeErrorMessage(err), nil)
			}
			return nil
		},
		send: func(ctx context.Context, transport nativeprotocol.ApprovalTransport) error {
			if !answering {
				return transport.DecideApproval(ctx, req.RequestID, req.Decision)
			}
			answerer, ok := transport.(nativeprotocol.QuestionTransport)
			if !ok {
				return &nativeprotocol.Error{Code: nativeprotocol.CodeInvalidState, Op: op, Message: "question transport unavailable"}
			}
			return answerer.AnswerQuestion(ctx, req.RequestID, req.Answers)
		},
		answers: func(p nativeprotocol.PendingApproval) (map[string][]string, bool) {
			if !answering {
				return nil, false
			}
			return nativeprotocol.SummarizeAnswers(provider, p, req.Answers)
		},
	})
}

func (s *Server) sessionProvider(ctx context.Context, sessionID string) (nativeprotocol.Provider, error) {
	stored, err := s.durableStore.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return nativeprotocol.Provider(stored.Agent), nil
}

func nativeErrorMessage(err error) string {
	if native, ok := err.(*nativeprotocol.Error); ok {
		return native.Message
	}
	return err.Error()
}
