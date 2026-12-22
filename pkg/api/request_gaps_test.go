package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// racingFixture answers DecideApproval with a fixed error, as a transport does
// when expiry claims the request between the handler's check and its claim.
type racingFixture struct {
	approvalFixture
	err   error
	state nativeprotocol.RequestState
}

func (f *racingFixture) DecideApproval(context.Context, json.RawMessage, string) error {
	f.calls++
	return f.err
}

func (f *racingFixture) LookupRequest(json.RawMessage) (nativeprotocol.PendingApproval, nativeprotocol.RequestState) {
	if len(f.pending) == 0 {
		return nativeprotocol.PendingApproval{}, nativeprotocol.RequestAbsent
	}
	return f.pending[0], f.state
}

func eventPayloads(t *testing.T, store durable.Store, sessionID, eventType string) []json.RawMessage {
	t.Helper()
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: sessionID, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var out []json.RawMessage
	for _, event := range page.Events {
		if event.Type == eventType {
			out = append(out, event.Payload)
		}
	}
	return out
}

func TestDecisionRacingExpiryIsRefusedAsExpired(t *testing.T) {
	for _, test := range []struct {
		name  string
		state nativeprotocol.RequestState
		err   error
		calls int
	}{
		// Expiry claimed it between the listing and the claim.
		{"claimed during the decision", nativeprotocol.RequestPending, &nativeprotocol.Error{Code: nativeprotocol.CodeExpired, Message: "request expired"}, 1},
		// Expiry claimed it and its decline write has not finished.
		{"decline in flight", nativeprotocol.RequestExpiring, nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, base, r := approvalServer(t)
			f := &racingFixture{approvalFixture: *base, err: test.err, state: test.state}
			f.pending[0].Timeout = "1m0s"
			s.native["s1"] = newActiveNativeSession(f)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/s1/approvals", strings.NewReader(`{"request_id":42,"decision":"accept","idempotency_key":"late"}`)))
			if w.Code != 409 || !strings.Contains(w.Body.String(), `"approval_expired"`) || !strings.Contains(w.Body.String(), "AgentD is sending the provider a decline") {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
			if f.calls != test.calls {
				t.Fatalf("transport calls %d", f.calls)
			}
			if got := eventPayloads(t, s.durableStore, "s1", "approval.resolved"); len(got) != 0 {
				t.Fatalf("a refused decision was recorded as resolved: %s", got)
			}
		})
	}
}

func TestUnknownDeliveryRecordsATerminalEvent(t *testing.T) {
	s, f, r := approvalServer(t)
	f.fail = true
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/s1/approvals", strings.NewReader(`{"request_id":42,"decision":"accept","idempotency_key":"unknown","actor":"ops"}`)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "delivery unknown") {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	got := eventPayloads(t, s.durableStore, "s1", "approval.resolved")
	if len(got) != 1 {
		t.Fatalf("resolved events %s", got)
	}
	var resolved approvalEvent
	_ = json.Unmarshal(got[0], &resolved)
	if !resolved.DeliveryUnknown || resolved.Decision != "accept" || resolved.DecidedBy != "client" || resolved.Actor != "ops" {
		t.Fatalf("resolved %s", got[0])
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/s1/approvals", strings.NewReader(`{"request_id":42,"decision":"accept","idempotency_key":"unknown"}`)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "delivery is unknown") {
		t.Fatalf("retry status %d body %s", w.Code, w.Body.String())
	}
}

// recoveryServer is a server over a store holding one running Codex session
// whose generation recorded the given requests before a restart.
func recoveryServer(t *testing.T) (*Server, durable.Store) {
	t.Helper()
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.CreateSession(ctx, durable.CreateSessionParams{SessionID: "s1", IdempotencyKey: "k", RequestHash: "sha256:x", RequestManifest: json.RawMessage(`{}`), Agent: "codex", Runtime: "local", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{SessionID: "s1", Runtime: "local", ContainerID: "local-1", ImageReference: "x", ImageDigest: "sha256:x", SandboxProfile: "x", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return &Server{durableStore: store, eventBroker: eventstream.New(store), native: map[string]*activeNativeSession{}}, store
}

func recordRequested(t *testing.T, s *Server, p nativeprotocol.PendingApproval) {
	t.Helper()
	if err := recordApproval(context.Background(), s.eventBroker, "s1", 1, nativeprotocol.ProviderCodex, p, nil, p.RequestedAt); err != nil {
		t.Fatal(err)
	}
}

func TestRestartClosesRequestsThatCannotBeReattached(t *testing.T) {
	s, store := recoveryServer(t)
	now := time.Now().UTC().Round(0)
	open := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`1`), Method: "item/commandExecution/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: now, ExpiresAt: now.Add(time.Hour), Timeout: "1h0m0s"}
	question := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`2`), Method: nativeprotocol.CodexQuestionMethod, Kind: nativeprotocol.RequestKindQuestion, RequestedAt: now, ExpiresAt: now.Add(time.Hour), Timeout: "1h0m0s",
		Params: json.RawMessage(`{"questions":[{"id":"a","header":"h","question":"q?"}]}`)}
	delivered := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`3`), Method: "item/fileChange/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: now, ExpiresAt: now.Add(time.Hour), Timeout: "1h0m0s"}
	finished := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`4`), Method: "item/fileChange/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: now, ExpiresAt: now.Add(time.Hour), Timeout: "1h0m0s"}
	for _, p := range []nativeprotocol.PendingApproval{open, question, delivered, finished} {
		recordRequested(t, s, p)
	}
	if err := recordApproval(context.Background(), s.eventBroker, "s1", 1, nativeprotocol.ProviderCodex, finished, &requestOutcome{Phase: eventstream.ApprovalExpired, Reason: "timeout"}, now); err != nil {
		t.Fatal(err)
	}
	// A decision reached the provider; the daemon stopped before approval.resolved.
	control, err := s.nativeControlParamsContext(context.Background(), "s1", approvalControlKey(delivered.RequestID), "approval", map[string]any{"request_id": delivered.RequestID, "decision": "decline"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.eventBroker.BeginControl(context.Background(), control); err != nil {
		t.Fatal(err)
	}
	if _, err := s.eventBroker.CompleteControl(context.Background(), control); err != nil {
		t.Fatal(err)
	}

	s.reconcileMissingGenerations(map[string]struct{}{}, []string{"local"})
	s.reconcileMissingGenerations(map[string]struct{}{}, []string{"local"}) // repeat-safe

	outcomes := map[string]approvalEvent{}
	for _, phase := range []string{"approval.resolved", "approval.expired", "approval.cancelled"} {
		for _, raw := range eventPayloads(t, store, "s1", phase) {
			var event approvalEvent
			_ = json.Unmarshal(raw, &event)
			if _, dup := outcomes[string(event.RequestID)]; dup {
				t.Fatalf("request %s has two outcomes", event.RequestID)
			}
			event.Decision = phase + ":" + event.Decision + ":" + event.Reason
			outcomes[string(event.RequestID)] = event
		}
	}
	want := map[string]string{
		"1": "approval.cancelled::agentd_restarted",
		"2": "approval.cancelled::agentd_restarted",
		"3": "approval.resolved:decline:",
		"4": "approval.expired::timeout",
	}
	for id, phase := range want {
		if outcomes[id].Decision != phase {
			t.Fatalf("request %s: %q, want %q (all %+v)", id, outcomes[id].Decision, phase, outcomes)
		}
	}
	if got := eventPayloads(t, store, "s1", "question.cancelled"); len(got) != 1 || !strings.Contains(string(got[0]), `"agentd_restarted"`) {
		t.Fatalf("question.cancelled %s", got)
	}
}

func TestReattachRestoresTheRecordedClock(t *testing.T) {
	s, _ := recoveryServer(t)
	requestedAt := time.Now().Add(-3 * time.Minute).UTC().Round(0)
	open := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`"o"`), Method: "item/commandExecution/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: requestedAt, ExpiresAt: requestedAt.Add(5 * time.Minute), Timeout: "5m0s", CanAccept: true}
	ended := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`"e"`), Method: "item/commandExecution/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: requestedAt, ExpiresAt: requestedAt.Add(5 * time.Minute), Timeout: "5m0s"}
	recordRequested(t, s, open)
	recordRequested(t, s, ended)
	if err := recordApproval(context.Background(), s.eventBroker, "s1", 1, nativeprotocol.ProviderCodex, ended, &requestOutcome{Phase: eventstream.ApprovalResolved, Decision: "accept", DecidedBy: "client"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	restored := s.restoredRequests("s1", 1)
	if len(restored) != 2 {
		t.Fatalf("restored %+v", restored)
	}
	byID := map[string]nativeprotocol.RestoredRequest{}
	for _, r := range restored {
		byID[string(r.RequestID)] = r
	}
	if o := byID[`"o"`]; o.Ended || !o.RequestedAt.Equal(requestedAt) || !o.ExpiresAt.Equal(requestedAt.Add(5*time.Minute)) || o.Timeout != "5m0s" || o.Method != open.Method {
		t.Fatalf("open request %+v", o)
	}
	if !byID[`"e"`].Ended {
		t.Fatalf("answered request would reopen: %+v", byID[`"e"`])
	}
	if got := eventPayloads(t, s.durableStore, "s1", "approval.cancelled"); len(got) != 0 {
		t.Fatalf("reattach cancelled a live request: %s", got)
	}
}

// A decision that claimed the request and then failed (here the transport
// closed while the decision waited for the write gate) records the request's
// only outcome. A failure before the claim records nothing: the request is
// still pending and its expiry will end it.
func TestDecisionFailingAfterTheClaimRecordsOneOutcome(t *testing.T) {
	for _, test := range []struct {
		name     string
		err      error
		status   int
		resolved int
	}{
		{"closed after the claim", &nativeprotocol.ClaimedError{Err: &nativeprotocol.Error{Code: nativeprotocol.CodeInvalidState, Message: "native input delivery is closed or uncertain"}}, 503, 1},
		{"encode failure before the claim", &nativeprotocol.Error{Code: nativeprotocol.CodeEncode, Message: "encode response"}, 409, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, base, r := approvalServer(t)
			f := &racingFixture{approvalFixture: *base, err: test.err, state: nativeprotocol.RequestPending}
			s.native["s1"] = newActiveNativeSession(f)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/s1/approvals", strings.NewReader(`{"request_id":42,"decision":"accept","idempotency_key":"k"}`)))
			if w.Code != test.status {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
			got := eventPayloads(t, s.durableStore, "s1", "approval.resolved")
			if len(got) != test.resolved {
				t.Fatalf("resolved events %s", got)
			}
			if test.resolved == 1 && !strings.Contains(string(got[0]), `"delivery_unknown":true`) {
				t.Fatalf("resolved %s", got[0])
			}
		})
	}
}
