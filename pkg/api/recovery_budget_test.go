package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// slowHistoryStore reads event pages slowly, as a long history on a loaded
// machine does.
type slowHistoryStore struct {
	durable.Store
	delay time.Duration
}

func (s slowHistoryStore) ListEvents(ctx context.Context, query durable.EventQuery) (durable.EventPage, error) {
	time.Sleep(s.delay)
	return s.Store.ListEvents(ctx, query)
}

func orphanedSessions(t *testing.T, store durable.Store, broker *eventstream.Broker, ids ...string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Round(0)
	for _, id := range ids {
		if _, err := store.CreateSession(ctx, durable.CreateSessionParams{SessionID: id, IdempotencyKey: id, RequestHash: "sha256:x", RequestManifest: json.RawMessage(`{}`), Agent: "codex", Runtime: "local", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{SessionID: id, Runtime: "local", ContainerID: "local-" + id, ImageReference: "x", ImageDigest: "sha256:x", SandboxProfile: "x", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		p := nativeprotocol.PendingApproval{RequestID: json.RawMessage(`1`), Method: "item/commandExecution/requestApproval", Kind: nativeprotocol.RequestKindApproval, RequestedAt: now, ExpiresAt: now.Add(time.Hour), Timeout: "1h0m0s"}
		if err := recordApproval(ctx, broker, id, 1, nativeprotocol.ProviderCodex, p, nil, now); err != nil {
			t.Fatal(err)
		}
	}
}

// The request scan of one session must not spend the time the next session
// needs: with each scan slower than the whole listing deadline, every session
// is still reconciled.
func TestRestartRequestScanDoesNotStarveLaterSessions(t *testing.T) {
	previous := reconcileListTimeout
	reconcileListTimeout = 300 * time.Millisecond
	t.Cleanup(func() { reconcileListTimeout = previous })
	inner := memory.New()
	t.Cleanup(func() { _ = inner.Close() })
	store := slowHistoryStore{Store: inner, delay: 400 * time.Millisecond}
	broker := eventstream.New(store)
	orphanedSessions(t, inner, eventstream.New(inner), "a", "b", "c")
	s := &Server{durableStore: store, eventBroker: broker, native: map[string]*activeNativeSession{}}

	s.reconcileMissingGenerations(map[string]struct{}{}, []string{"local"})

	for _, id := range []string{"a", "b", "c"} {
		generation, err := inner.GetGeneration(context.Background(), id, 1)
		if err != nil || generation.State != durable.GenerationLost {
			t.Fatalf("session %s generation %+v err %v", id, generation, err)
		}
		if got := eventPayloads(t, inner, id, "approval.cancelled"); len(got) != 1 {
			t.Fatalf("session %s cancellations %s", id, got)
		}
	}
}

// Nothing is recorded after a generation's terminal event, even when the
// generation's own state was not updated before the restart.
func TestRestartRecordsNothingAfterTheTerminalEvent(t *testing.T) {
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	broker := eventstream.New(store)
	orphanedSessions(t, store, broker, "s1")
	if _, err := broker.IngestTerminal(context.Background(), eventstream.TerminalParams{SessionID: "s1", Generation: 1, Timestamp: time.Now().UTC(), Reason: "failed", ExitCode: 1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{durableStore: store, eventBroker: broker, native: map[string]*activeNativeSession{}}

	s.reconcileMissingGenerations(map[string]struct{}{}, []string{"local"})

	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: "s1", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	terminalSeen := false
	for _, event := range page.Events {
		if terminalSeen {
			t.Fatalf("%s recorded after the terminal event", event.Type)
		}
		terminalSeen = terminalSeen || event.Stream == durable.StreamTerminal
	}
	if got := eventPayloads(t, store, "s1", "approval.cancelled"); len(got) != 0 {
		t.Fatalf("cancellations %s", got)
	}
}
