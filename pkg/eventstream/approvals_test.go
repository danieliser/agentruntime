package eventstream

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"github.com/danieliser/agentruntime/pkg/durable/sqlite"
)

func approvalParams(phase string, at int64, payload string) ApprovalParams {
	return ApprovalParams{
		SessionID: "session-approval", Generation: 1, RequestID: json.RawMessage(`"r1"`),
		Phase: phase, Timestamp: time.Unix(at, 0).UTC(), Payload: json.RawMessage(payload),
	}
}

func TestApprovalLifecycleEventsReplayInSequence(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-approval")
	broker := New(store)

	requested, created, err := broker.IngestApproval(ctx, approvalParams(ApprovalRequested, 300, `{"request_id":"r1","expires_at":"x"}`))
	if err != nil || !created || requested.Type != "approval.requested" || requested.Stream != durable.StreamControl {
		t.Fatalf("requested %+v created %v err %v", requested, created, err)
	}
	// A reattached provider replays its request with a fresh clock: the first
	// immutable record wins and nothing is appended.
	again, created, err := broker.IngestApproval(ctx, approvalParams(ApprovalRequested, 301, `{"request_id":"r1","expires_at":"y"}`))
	if err != nil || created || again.Sequence != requested.Sequence {
		t.Fatalf("repeat requested %+v created %v err %v", again, created, err)
	}
	if _, found, err := broker.ApprovalOutcome(ctx, "session-approval", 1, json.RawMessage(`"r1"`)); err != nil || found {
		t.Fatalf("pending approval has an outcome: found %v err %v", found, err)
	}
	expired, created, err := broker.IngestApproval(ctx, approvalParams(ApprovalExpired, 302, `{"request_id":"r1"}`))
	if err != nil || !created || expired.Type != "approval.expired" {
		t.Fatalf("expired %+v created %v err %v", expired, created, err)
	}
	// Only one terminal outcome per request and generation.
	resolved, created, err := broker.IngestApproval(ctx, approvalParams(ApprovalResolved, 303, `{"request_id":"r1","decision":"accept"}`))
	if err != nil || created || resolved.EventID != expired.EventID {
		t.Fatalf("second outcome %+v created %v err %v", resolved, created, err)
	}
	outcome, found, err := broker.ApprovalOutcome(ctx, "session-approval", 1, json.RawMessage(`"r1"`))
	if err != nil || !found || outcome.Type != "approval.expired" {
		t.Fatalf("outcome %+v found %v err %v", outcome, found, err)
	}

	subscription, err := broker.Subscribe(ctx, "session-approval", 0, 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subscription.Close() })
	var types []string
	for i := 0; i < 2; i++ {
		event, err := subscription.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.Sequence != int64(i+1) {
			t.Fatalf("sequence %d at %d", event.Sequence, i)
		}
		types = append(types, event.Type)
	}
	if types[0] != "approval.requested" || types[1] != "approval.expired" {
		t.Fatalf("replayed %v", types)
	}
}

func TestApprovalEventRejectsUnknownPhaseAndInvalidID(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-approval")
	broker := New(store)
	if _, _, err := broker.IngestApproval(ctx, approvalParams("granted", 300, `{}`)); !durable.IsCode(err, durable.CodeInvalidArgument) {
		t.Fatalf("unknown phase err %v", err)
	}
	bad := approvalParams(ApprovalRequested, 300, `{}`)
	bad.RequestID = json.RawMessage(`{}`)
	if _, _, err := broker.IngestApproval(ctx, bad); !durable.IsCode(err, durable.CodeInvalidArgument) {
		t.Fatalf("invalid id err %v", err)
	}
}

func TestApprovalEventsSurviveSQLiteReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agentd.db")
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createStreamSession(t, ctx, store, "session-approval")
	broker := New(store)
	for i, phase := range []string{ApprovalRequested, ApprovalResolved} {
		if _, created, err := broker.IngestApproval(ctx, approvalParams(phase, int64(300+i), `{"request_id":"r1"}`)); err != nil || !created {
			t.Fatalf("%s created %v err %v", phase, created, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	broker = New(reopened)
	outcome, found, err := broker.ApprovalOutcome(ctx, "session-approval", 1, json.RawMessage(`"r1"`))
	if err != nil || !found || outcome.Type != "approval.resolved" || outcome.Sequence != 2 {
		t.Fatalf("outcome %+v found %v err %v", outcome, found, err)
	}
	if _, created, err := broker.IngestApproval(ctx, approvalParams(ApprovalExpired, 310, `{"request_id":"r1"}`)); err != nil || created {
		t.Fatalf("expiry after a durable decision created %v err %v", created, err)
	}
}

func TestQuestionEventsAreAFamilyBesideApprovals(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-approval")
	broker := New(store)
	question := func(phase string, at int64) ApprovalParams {
		p := approvalParams(phase, at, `{"request_id":"r1"}`)
		p.Family = FamilyQuestion
		return p
	}
	approval, _, err := broker.IngestApproval(ctx, approvalParams(ApprovalRequested, 300, `{"request_id":"r1"}`))
	if err != nil {
		t.Fatal(err)
	}
	requested, created, err := broker.IngestApproval(ctx, question(QuestionRequested, 300))
	if err != nil || !created || requested.Type != "question.requested" || requested.EventID == approval.EventID {
		t.Fatalf("question.requested %+v created %v err %v", requested, created, err)
	}
	if _, _, err := broker.IngestApproval(ctx, question(ApprovalResolved, 301)); err == nil {
		t.Fatal("approval phase accepted in the question family")
	}
	answered, created, err := broker.IngestApproval(ctx, question(QuestionAnswered, 302))
	if err != nil || !created || answered.Type != "question.answered" {
		t.Fatalf("answered %+v created %v err %v", answered, created, err)
	}
	if again, created, err := broker.IngestApproval(ctx, question(QuestionExpired, 303)); err != nil || created || again.EventID != answered.EventID {
		t.Fatalf("second question outcome %+v created %v err %v", again, created, err)
	}
	// The approval family keeps its own outcome slot.
	if _, found, err := broker.ApprovalOutcome(ctx, "session-approval", 1, json.RawMessage(`"r1"`)); err != nil || found {
		t.Fatalf("question outcome leaked into approvals: %v %v", found, err)
	}
	recorded, _, err := broker.RecordedRequests(ctx, "session-approval", 1)
	if err != nil || len(recorded) != 1 || !recorded[0].Question || !recorded[0].QuestionEnded || recorded[0].ApprovalEnded || !recorded[0].Open() {
		t.Fatalf("recorded %+v err %v", recorded, err)
	}
}
