package api

import (
	"fmt"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// requestClocks are the pending-request clocks a native session runs with,
// and any requests restored from AgentD's records after a restart.
type requestClocks struct {
	Approval time.Duration
	Question time.Duration
	Restored []nativeprotocol.RestoredRequest
	// AwaitControls waits for a client decision already in flight. The
	// session waits for it before cancelling what is left and writing its
	// terminal event, so a decision's events never follow that event.
	AwaitControls func()
}

// awaiting returns c set to wait for the controls of the session in ref.
func (c requestClocks) awaiting(ref *activeNativeSessionRef) requestClocks {
	c.AwaitControls = ref.awaitControls
	return c
}

// resolveQuestionTimeout returns the question timeout a session runs with.
// It is a separate setting from approval_timeout because the two are answered
// differently: approvals are often decided by a policy client in seconds,
// questions wait for a person to read and write an answer. With neither
// question_timeout nor a daemon --question-timeout, questions keep the
// session's approval timeout, as they did in 2.6.7 when Claude's questions
// were plain approvals. An explicit value follows the approval_timeout rules:
// 1s to 24h and no longer than the session timeout.
func resolveQuestionTimeout(request SessionRequest, daemonDefault, approval time.Duration) (time.Duration, error) {
	if request.QuestionTimeout == "" {
		if daemonDefault > 0 {
			return daemonDefault, nil
		}
		return approval, nil
	}
	timeout, err := time.ParseDuration(request.QuestionTimeout)
	if err != nil {
		return 0, fmt.Errorf("question_timeout must be a duration such as \"30m\": %w", err)
	}
	if err := ValidateApprovalTimeout(timeout); err != nil {
		return 0, fmt.Errorf("question_timeout %s: %w", request.QuestionTimeout, err)
	}
	if session := request.EffectiveTimeout(); timeout > session {
		return 0, fmt.Errorf("question_timeout %s exceeds the session timeout %s; set timeout to at least %s", timeout, session, timeout)
	}
	return timeout, nil
}

// resolveRequestClocks validates a new session's approval and question
// timeouts.
func (s *Server) resolveRequestClocks(request SessionRequest) (requestClocks, error) {
	approval, err := resolveApprovalTimeout(request, s.defaultApprovalTimeout())
	if err != nil {
		return requestClocks{}, err
	}
	question, err := resolveQuestionTimeout(request, s.defaultQuestionTimeout(), approval)
	if err != nil {
		return requestClocks{}, err
	}
	return requestClocks{Approval: approval, Question: question}, nil
}

// storedRequestClocks resolves the clocks for a request AgentD admitted
// earlier. Admission already validated them, so an error falls back to the
// daemon defaults rather than stranding a recovered session.
func (s *Server) storedRequestClocks(request SessionRequest) requestClocks {
	approval := s.storedApprovalTimeout(request)
	question, err := resolveQuestionTimeout(request, s.defaultQuestionTimeout(), approval)
	if err != nil {
		question, _ = resolveQuestionTimeout(SessionRequest{}, s.defaultQuestionTimeout(), approval)
	}
	return requestClocks{Approval: approval, Question: question}
}

func (s *Server) defaultQuestionTimeout() time.Duration {
	if s == nil {
		return 0
	}
	return s.questionTimeout
}

// questionCapabilities reports the question clock, events and answer route.
type questionCapabilities struct {
	RequestField   string            `json:"request_field"`
	DefaultTimeout string            `json:"default_timeout"`
	InheritsFrom   string            `json:"inherits_from,omitempty"`
	MinimumTimeout string            `json:"minimum_timeout"`
	MaximumTimeout string            `json:"maximum_timeout"`
	BoundedBy      string            `json:"bounded_by"`
	Events         []string          `json:"events"`
	ExpiredCode    string            `json:"expired_code"`
	AnswerRoute    string            `json:"answer_route"`
	Providers      map[string]string `json:"providers"`
}

func (s *Server) questionCapabilities() questionCapabilities {
	capabilities := questionCapabilities{
		RequestField:   "question_timeout",
		MinimumTimeout: MinApprovalTimeout.String(),
		MaximumTimeout: MaxApprovalTimeout.String(),
		BoundedBy:      "timeout",
		Events:         []string{"question.requested", "question.answered", "question.expired", "question.cancelled"},
		ExpiredCode:    string(durable.CodeQuestionExpired),
		AnswerRoute:    "/api/v1/sessions/{id}/questions",
		Providers: map[string]string{
			string(nativeprotocol.ProviderClaude): nativeprotocol.ClaudeQuestionTool,
			string(nativeprotocol.ProviderCodex):  nativeprotocol.CodexQuestionMethod,
		},
	}
	if daemon := s.defaultQuestionTimeout(); daemon > 0 {
		capabilities.DefaultTimeout = daemon.String()
	} else {
		capabilities.DefaultTimeout = s.defaultApprovalTimeout().String()
		capabilities.InheritsFrom = "approval_timeout"
	}
	return capabilities
}
