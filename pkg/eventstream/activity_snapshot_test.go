package eventstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/danieliser/agentruntime/pkg/durable"
	"reflect"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable/memory"
)

func TestSessionActivityStopsAtSnapshotTail(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	defer store.Close()
	createStreamSession(t, ctx, store, "snapshot")
	broker := New(store)
	ingestClaudeDelta(t, ctx, broker, "snapshot", 1)
	snapshot, err := store.GetSession(ctx, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	ingestClaudeDelta(t, ctx, broker, "snapshot", 2)
	activity, err := SessionActivity(ctx, store, snapshot, time.Unix(300, 0))
	if err != nil {
		t.Fatal(err)
	}
	if activity.LastEventAt == nil || !activity.LastEventAt.Equal(time.Unix(201, 0)) {
		t.Fatalf("activity escaped snapshot tail %d: %+v", snapshot.LastSequence, activity)
	}
}

type activityStore struct {
	durable.Store
	cursors []int64
	fail    bool
}

func (s *activityStore) ListEvents(ctx context.Context, q durable.EventQuery) (durable.EventPage, error) {
	s.cursors = append(s.cursors, q.AfterSequence)
	if s.fail {
		return durable.EventPage{}, context.DeadlineExceeded
	}
	return s.Store.ListEvents(ctx, q)
}

func TestActivityTrackerReusesTailAndReconstructsAfterFailure(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	defer base.Close()
	store := &activityStore{Store: base}
	createStreamSession(t, ctx, store, "incremental")
	broker := New(store)
	var tracker ActivityTracker
	now := time.Unix(300, 0)
	check := func(snapshot durable.Session) Activity {
		t.Helper()
		got, err := tracker.SessionActivity(ctx, store, snapshot, now)
		if err != nil {
			t.Fatal(err)
		}
		want, err := SessionActivity(ctx, base, snapshot, now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cache=%+v replay=%+v", got, want)
		}
		return got
	}
	ingestClaudeDelta(t, ctx, broker, "incremental", 1)
	old, _ := store.GetSession(ctx, "incremental")
	check(old)
	before := len(store.cursors)
	check(old)
	if len(store.cursors) != before {
		t.Fatal("unchanged poll replayed history")
	}
	ingestClaudeDelta(t, ctx, broker, "incremental", 2)
	current, _ := store.GetSession(ctx, "incremental")
	check(current)
	if store.cursors[len(store.cursors)-1] != 1 {
		t.Fatalf("incremental cursor=%v", store.cursors)
	}
	check(old) // An older in-flight GET cannot corrupt the newer cached snapshot.
	before = len(store.cursors)
	check(current)
	if len(store.cursors) != before {
		t.Fatal("old request replaced the newer cache")
	}
	ingestClaudeDelta(t, ctx, broker, "incremental", 3)
	current, _ = store.GetSession(ctx, "incremental")
	store.fail = true
	if _, err := tracker.SessionActivity(ctx, store, current, now); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	store.fail = false
	check(current)
	if store.cursors[len(store.cursors)-1] != 0 {
		t.Fatal("failed replay was cached")
	}
	current.State = durable.StateCompleted
	if check(current).RunningTurn {
		t.Fatal("terminal session reported a running turn")
	}
}

func TestActivityTrackerSubagentsGenerationAndEviction(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	defer store.Close()
	createStreamSession(t, ctx, store, "children")
	var tracker ActivityTracker
	for i, ev := range []durable.AppendEventParams{
		{Type: "subagent.started", Payload: json.RawMessage(`{"subagent_thread_id":"tool"}`)},
		{Type: "subagent.started", Payload: json.RawMessage(`{"subagent_thread_id":"child","task_tool_use_id":"tool"}`)},
		{Type: "subagent.completed", Payload: json.RawMessage(`{"subagent_thread_id":"tool"}`)},
	} {
		ev.SessionID = "children"
		ev.Generation = 1
		ev.EventID = fmt.Sprint(i)
		ev.SchemaVersion = "1.0"
		ev.Stream = durable.StreamProviderStdout
		ev.Timestamp = time.Unix(200+int64(i), 0)
		if _, err := store.AppendEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := store.GetSession(ctx, "children")
		got, err := tracker.SessionActivity(ctx, store, snapshot, time.Unix(300, 0))
		want, _ := SessionActivity(ctx, store, snapshot, time.Unix(300, 0))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("cache=%+v replay=%+v err=%v", got, want, err)
		}
	}
	snapshot, _ := store.GetSession(ctx, "children")
	snapshot.ActiveGeneration = 2
	got, err := tracker.SessionActivity(ctx, store, snapshot, time.Unix(300, 0))
	if err != nil || got.ActiveSubagents != 0 {
		t.Fatalf("generation leaked children: %+v %v", got, err)
	}
	for i := range 300 {
		_, err := tracker.SessionActivity(ctx, store, durable.Session{ID: fmt.Sprint(i)}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(tracker.entries) > 256 {
		t.Fatal("unbounded cache")
	}
}

type blockedActivityStore struct {
	durable.Store
	entered chan struct{}
	release chan struct{}
}

func (s *blockedActivityStore) ListEvents(ctx context.Context, q durable.EventQuery) (durable.EventPage, error) {
	close(s.entered)
	<-s.release
	return s.Store.ListEvents(ctx, q)
}
func TestActivityTrackerQueuedPollHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	defer base.Close()
	createStreamSession(t, ctx, base, "blocked")
	ingestClaudeDelta(t, ctx, New(base), "blocked", 1)
	snapshot, _ := base.GetSession(ctx, "blocked")
	store := &blockedActivityStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	var tracker ActivityTracker
	first := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(ctx, store, snapshot, time.Now()); first <- err }()
	<-store.entered
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	queued := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(cancelled, store, snapshot, time.Now()); queued <- err }()
	select {
	case err := <-queued:
		if !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	case <-time.After(100 * time.Millisecond):
		close(store.release)
		<-first
		<-queued
		t.Fatal("poll ignored cancellation while waiting for the same session")
	}
	close(store.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}
