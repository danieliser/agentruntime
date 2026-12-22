package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"
)

// DefaultApprovalTimeout is how long a provider approval stays pending when
// neither the daemon nor the session chooses another value.
const DefaultApprovalTimeout = 5 * time.Minute

// Kinds of pending provider request. A question is a request that asks the
// user for an answer rather than consent: Claude's AskUserQuestion tool and
// Codex item/tool/requestUserInput. Both kinds share one pending set, one
// clock rule and one claim-before-write rule.
const (
	RequestKindApproval = "approval"
	RequestKindQuestion = "question"
)

// PendingApproval is live provider authority, never reconstructed from history.
// Questions are pending approvals of Kind "question".
type PendingApproval struct {
	RequestID   json.RawMessage `json:"request_id"`
	Method      string          `json:"method"`
	Params      json.RawMessage `json:"params"`
	Kind        string          `json:"kind"`
	RequestedAt time.Time       `json:"requested_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
	// Timeout is the approval timeout in force when the request arrived.
	Timeout   string `json:"timeout"`
	CanAccept bool   `json:"can_accept"`
	Warning   string `json:"warning,omitempty"`

	// recorded is false until the owner has stored the record that opened
	// the request, when the transport holds requests until then.
	recorded bool
	// restored marks a request AgentD recorded before a restart whose
	// provider record has not been read again yet; it has no Params.
	restored bool
}

// IsQuestion reports whether the request asks the user for an answer.
func (p PendingApproval) IsQuestion() bool { return p.Kind == RequestKindQuestion }

// Approval phases AgentD itself ends a pending approval with. A client
// decision is reported by the API layer, which knows who sent it.
const (
	ApprovalPhaseExpired   = "expired"
	ApprovalPhaseCancelled = "cancelled"
)

// ApprovalOutcome reports that a pending approval ended without a client
// decision: it expired (reason "timeout"), the provider withdrew it
// ("provider_withdrew"), or the provider process ended ("session_ended").
type ApprovalOutcome struct {
	Approval PendingApproval
	Phase    string
	Reason   string
	// ProviderNotified is true for an expiry whose decline reached the
	// provider's stdin. A false expiry also closes the transport.
	ProviderNotified bool
	At               time.Time
}
type ApprovalTransport interface {
	PendingApprovals() []PendingApproval
	DecideApproval(context.Context, json.RawMessage, string) error
}

// QuestionTransport answers pending questions.
type QuestionTransport interface {
	ApprovalTransport
	AnswerQuestion(context.Context, json.RawMessage, map[string][]string) error
}

// RequestState is where a request stands in its transport.
type RequestState int

const (
	RequestAbsent RequestState = iota
	RequestPending
	// RequestExpiring: its clock ran out and AgentD declines it (or has
	// claimed it to do so); a client response is refused as expired.
	RequestExpiring
)

// RequestLookup finds one request, including one whose clock ran out.
type RequestLookup interface {
	LookupRequest(json.RawMessage) (PendingApproval, RequestState)
}

// RecordingTransport is implemented by a transport configured with
// HoldUntilRecorded.
type RecordingTransport interface {
	MarkApprovalRecorded(json.RawMessage)
}

// RequestConfig configures the pending-request clock. Call ConfigureRequests
// before Start.
type RequestConfig struct {
	// ApprovalTimeout applies to approvals; non-positive means
	// DefaultApprovalTimeout.
	ApprovalTimeout time.Duration
	// QuestionTimeout applies to questions; non-positive means the approval
	// timeout.
	QuestionTimeout time.Duration
	// Observer is told when a request ends without a client decision. It runs
	// outside transport locks and must not call back into the transport.
	Observer func(ApprovalOutcome)
	// HoldUntilRecorded keeps a new request out of PendingApprovals and away
	// from expiry until MarkApprovalRecorded, so AgentD's lifecycle events
	// follow the provider record that opened the request. The owner must
	// call MarkApprovalRecorded even when storing that record failed, or the
	// request is never answerable and never expires.
	HoldUntilRecorded bool
	// Restored lists requests of this generation AgentD recorded before a
	// restart. Open ones keep their original clock; ended ones are not
	// reopened when the provider's output is read again.
	Restored []RestoredRequest
}

// RestoredRequest is a request AgentD already recorded in this generation.
type RestoredRequest struct {
	RequestID   json.RawMessage
	Method      string
	Kind        string
	RequestedAt time.Time
	ExpiresAt   time.Time
	Timeout     string
	// Ended is true when the request already has an outcome or a delivered
	// decision.
	Ended bool
}

func approvalKey(id json.RawMessage) string {
	var text string
	if json.Unmarshal(id, &text) == nil && text != "" && len(text) <= 256 {
		return "s:" + text
	}
	n, err := strconv.ParseInt(string(id), 10, 64)
	if err == nil && n >= 0 {
		return "n:" + strconv.FormatInt(n, 10)
	}
	return ""
}
func ValidApprovalRequestID(id json.RawMessage) bool { return approvalKey(id) != "" }

// ApprovalKey is the canonical form of a provider request ID: equal for the
// same string or non-negative integer however it was encoded, "" if invalid.
func ApprovalKey(id json.RawMessage) string { return approvalKey(id) }

// ConfigureApprovals sets how long new approvals stay pending and who is told
// when one ends without a client decision. Call it before Start. A
// non-positive timeout keeps DefaultApprovalTimeout. The observer runs outside
// transport locks and must not call back into the transport.
func (tr *StreamTransport) ConfigureApprovals(timeout time.Duration, observer func(ApprovalOutcome)) {
	tr.ConfigureRequests(RequestConfig{ApprovalTimeout: timeout, Observer: observer})
}

// ConfigureRequests sets the request clocks, the outcome observer and any
// requests restored from AgentD's own records. Call it before Start.
func (tr *StreamTransport) ConfigureRequests(config RequestConfig) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.approvalTimeout = config.ApprovalTimeout
	tr.questionTimeout = config.QuestionTimeout
	tr.approvalObserver = config.Observer
	tr.holdUntilRecorded = config.HoldUntilRecorded
	tr.endedRequests = make(map[string]struct{})
	if tr.approvals == nil {
		tr.approvals = make(map[string]PendingApproval)
	}
	for _, r := range config.Restored {
		key := approvalKey(r.RequestID)
		if key == "" {
			continue
		}
		if r.Ended {
			tr.endedRequests[key] = struct{}{}
			continue
		}
		tr.approvals[key] = PendingApproval{
			RequestID: append(json.RawMessage(nil), r.RequestID...), Method: r.Method, Kind: r.Kind,
			RequestedAt: r.RequestedAt, ExpiresAt: r.ExpiresAt, Timeout: r.Timeout,
			recorded: true, restored: true,
		}
	}
}

// MarkApprovalRecorded releases a held request once its provider record and
// AgentD's requested event are stored, or storing them failed.
func (tr *StreamTransport) MarkApprovalRecorded(id json.RawMessage) {
	key := approvalKey(id)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if p, ok := tr.approvals[key]; ok {
		p.recorded = true
		tr.approvals[key] = p
	}
}

func (tr *StreamTransport) reportApproval(outcome ApprovalOutcome) {
	tr.mu.RLock()
	observer := tr.approvalObserver
	tr.mu.RUnlock()
	if observer != nil {
		if outcome.At.IsZero() {
			outcome.At = time.Now().UTC()
		}
		observer(outcome)
	}
}

// observeApproval registers a provider approval request and returns it when it
// is new. A provider withdrawal of a pending request removes it and returns
// the cancellation; nothing is written to the provider for it. Both travel on
// the record that caused them, so they are stored after that record.
func (tr *StreamTransport) observeApproval(raw []byte) (*PendingApproval, *ApprovalOutcome) {
	var env struct {
		ID        json.RawMessage `json:"id"`
		Method    string          `json:"method"`
		Params    json.RawMessage `json:"params"`
		Type      string          `json:"type"`
		RequestID json.RawMessage `json:"request_id"`
		Request   json.RawMessage `json:"request"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil, nil
	}
	if withdrawn := tr.withdrawnApproval(env.Type, env.Method, env.RequestID, env.Params); withdrawn != "" {
		tr.mu.Lock()
		p, ok := tr.approvals[withdrawn]
		if ok {
			delete(tr.approvals, withdrawn)
		}
		tr.mu.Unlock()
		if !ok {
			return nil, nil
		}
		return nil, &ApprovalOutcome{Approval: p, Phase: ApprovalPhaseCancelled, Reason: "provider_withdrew", At: time.Now().UTC()}
	}
	p := PendingApproval{RequestID: env.ID, Method: env.Method, Params: env.Params, Kind: RequestKindApproval}
	if tr.adapter.Provider() == ProviderClaude {
		if env.Type != "control_request" {
			return nil, nil
		}
		var req struct {
			Subtype  string `json:"subtype"`
			ToolName string `json:"tool_name"`
		}
		if json.Unmarshal(env.Request, &req) != nil || req.Subtype != "can_use_tool" {
			return nil, nil
		}
		p.RequestID = env.RequestID
		p.Method = "can_use_tool"
		p.Params = env.Request
		// Accept keeps its 2.6.7 meaning (the tool runs with its own input);
		// answers go through AnswerQuestion.
		p.CanAccept = true
		if req.ToolName == ClaudeQuestionTool {
			p.Kind = RequestKindQuestion
		}
	} else {
		switch env.Method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
			p.CanAccept = true
		case "mcpServer/elicitation/request":
			p.CanAccept = isEmptyCodexToolConsent(env.Params)
		case "item/permissions/requestApproval":
		case CodexQuestionMethod:
			// Accepting without answers has no meaning for Codex.
			p.Kind = RequestKindQuestion
		default:
			return nil, nil
		}
	}
	if adapter, ok := tr.adapter.(interface{ approvalWarning(string) string }); ok {
		p.Warning = adapter.approvalWarning(env.Method)
	}
	key := approvalKey(p.RequestID)
	if key == "" {
		return nil, nil
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.approvals == nil {
		tr.approvals = make(map[string]PendingApproval)
	}
	if _, ended := tr.endedRequests[key]; ended {
		// A reattached provider's output repeats requests that already ended.
		return nil, nil
	}
	if existing, exists := tr.approvals[key]; exists {
		if existing.restored {
			// The repeated record of a restored request supplies what AgentD's
			// own record lacks; its clock and recorded events stay as they were.
			existing.Method, existing.Params, existing.CanAccept, existing.Warning = p.Method, p.Params, p.CanAccept, p.Warning
			existing.Kind, existing.restored = p.Kind, false
			tr.approvals[key] = existing
		}
		return nil, nil
	}
	timeout := tr.approvalTimeout
	if timeout <= 0 {
		timeout = DefaultApprovalTimeout
	}
	if p.IsQuestion() && tr.questionTimeout > 0 {
		timeout = tr.questionTimeout
	}
	now := time.Now().UTC()
	p.RequestedAt, p.ExpiresAt, p.Timeout = now, now.Add(timeout), timeout.String()
	p.recorded = !tr.holdUntilRecorded
	tr.approvals[key] = p
	return &p, nil
}

// withdrawnApproval returns the key of a request the provider no longer needs
// answered: Claude control_cancel_request, Codex serverRequest/resolved.
func (tr *StreamTransport) withdrawnApproval(kind, method string, requestID, params json.RawMessage) string {
	if tr.adapter.Provider() == ProviderClaude {
		if kind == "control_cancel_request" {
			return approvalKey(requestID)
		}
		return ""
	}
	if method != "serverRequest/resolved" {
		return ""
	}
	var resolved struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &resolved) != nil {
		return ""
	}
	return approvalKey(resolved.RequestID)
}

// CancelPendingApprovals reports every approval still pending as cancelled
// with reason "session_ended" and forgets it. The owner calls it once the
// provider process is gone and its records are stored; nothing can answer
// those requests any more.
func (tr *StreamTransport) CancelPendingApprovals() {
	tr.mu.Lock()
	ended := make([]PendingApproval, 0, len(tr.approvals))
	for key, p := range tr.approvals {
		ended = append(ended, p)
		delete(tr.approvals, key)
	}
	tr.mu.Unlock()
	sortApprovals(ended)
	for _, p := range ended {
		tr.reportApproval(ApprovalOutcome{Approval: p, Phase: ApprovalPhaseCancelled, Reason: "session_ended"})
	}
}

// PendingApprovals lists requests a client can still decide, questions
// included. It never ends a request itself: expiry belongs to the
// transport's expiry worker, which the provider's exit waits for.
func (tr *StreamTransport) PendingApprovals() []PendingApproval {
	now := time.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]PendingApproval, 0, len(tr.approvals))
	if tr.closed {
		return out
	}
	for _, p := range tr.approvals {
		if p.recorded && !p.restored && now.Before(p.ExpiresAt) {
			out = append(out, p)
		}
	}
	sortApprovals(out)
	return out
}

func (tr *StreamTransport) DecideApproval(ctx context.Context, id json.RawMessage, decision string) error {
	const op = "decide_native_approval"
	if decision != "accept" && decision != "decline" && decision != "cancel" {
		return newError(CodeInvalidArgument, op, "invalid approval decision", nil)
	}
	return tr.respond(ctx, op, id, func(p PendingApproval) ([]byte, error) {
		if decision == "accept" && !p.CanAccept {
			return nil, newError(CodeInvalidArgument, op, "approval input is unsupported", nil)
		}
		return tr.approvalResponse(p, decision)
	})
}

// AnswerQuestion sends the answers to a pending question. answers maps the
// question IDs ParseQuestions gives to one or more answers each.
func (tr *StreamTransport) AnswerQuestion(ctx context.Context, id json.RawMessage, answers map[string][]string) error {
	const op = "answer_native_question"
	return tr.respond(ctx, op, id, func(p PendingApproval) ([]byte, error) {
		if !p.IsQuestion() {
			return nil, newError(CodeInvalidArgument, op, "request is not a question", nil)
		}
		questions, err := ParseQuestions(tr.adapter.Provider(), p)
		if err != nil {
			return nil, err
		}
		if err := ValidateAnswers(questions, answers); err != nil {
			return nil, err
		}
		return questionAnswerResponse(tr.adapter.Provider(), p, questions, answers)
	})
}

// respond claims a pending request before writing its response, exactly once.
// A request the expiry worker claimed, or whose clock ran out, is refused
// with CodeExpired; nothing is written for it. Errors before the claim
// (expired, not pending, invalid input, encode) are *Error and leave the
// request pending; errors after it satisfy RequestClaimed.
func (tr *StreamTransport) respond(ctx context.Context, op string, id json.RawMessage, encode func(PendingApproval) ([]byte, error)) error {
	key := approvalKey(id)
	if key == "" {
		return newError(CodeInvalidArgument, op, "invalid approval request ID", nil)
	}
	tr.mu.Lock()
	p, ok := tr.approvals[key]
	if _, expiring := tr.expiring[key]; expiring || (ok && !time.Now().Before(p.ExpiresAt)) {
		tr.mu.Unlock()
		return newError(CodeExpired, op, "request expired; AgentD declines it", nil)
	}
	if !ok || tr.closed || !p.recorded || p.restored {
		tr.mu.Unlock()
		return newError(CodeInvalidState, op, "approval is not pending", nil)
	}
	raw, err := encode(p)
	if err != nil {
		tr.mu.Unlock()
		var native *Error
		if !errors.As(err, &native) {
			err = newError(CodeEncode, op, "encode response", err)
		}
		return err
	}
	// Claim before writing. Unknown delivery is not replayed as fresh consent.
	// From here on the request is gone from the pending set, so every
	// failure is reported as claimed: the caller owns its only outcome.
	delete(tr.approvals, key)
	tr.mu.Unlock()
	if err := tr.writeMessages(ctx, op, [][]byte{raw}); err != nil {
		return &ClaimedError{Err: err}
	}
	return nil
}

// LookupRequest reports one request: pending (as PendingApprovals lists it),
// expiring (its clock ran out, or the expiry worker claimed it and has not
// reported it yet), or absent.
func (tr *StreamTransport) LookupRequest(id json.RawMessage) (PendingApproval, RequestState) {
	key := approvalKey(id)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if p, ok := tr.expiring[key]; ok {
		return p, RequestExpiring
	}
	p, ok := tr.approvals[key]
	if !ok || tr.closed || !p.recorded || p.restored {
		return PendingApproval{}, RequestAbsent
	}
	if !time.Now().Before(p.ExpiresAt) {
		return p, RequestExpiring
	}
	return p, RequestPending
}

func sortApprovals(list []PendingApproval) {
	sort.Slice(list, func(i, j int) bool { return string(list[i].RequestID) < string(list[j].RequestID) })
}
