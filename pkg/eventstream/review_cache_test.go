package eventstream

import (
	"context"
	"errors"
	"fmt"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"reflect"
	"testing"
	"time"
)

func TestReviewActivityIsolationRestartAndEviction(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	defer store.Close()
	var tracker ActivityTracker
	now := time.Unix(300, 0)
	for _, id := range []string{"a", "b"} {
		createStreamSession(t, ctx, store, id)
	}
	ingestClaudeDelta(t, ctx, New(store), "a", 1)
	a, _ := store.GetSession(ctx, "a")
	b, _ := store.GetSession(ctx, "b")
	check := func(tr *ActivityTracker, s durable.Session) {
		t.Helper()
		got, err := tr.SessionActivity(ctx, store, s, now)
		want, werr := SessionActivity(ctx, store, s, now)
		if err != nil || werr != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s cached=%+v replay=%+v errors=%v %v", s.ID, got, want, err, werr)
		}
	}
	check(&tracker, a)
	check(&tracker, b)
	var restarted ActivityTracker
	check(&restarted, a)
	// Explicit eviction avoids relying on the map's arbitrary replacement choice.
	tracker.mu.Lock()
	delete(tracker.entries, a.ID)
	tracker.mu.Unlock()
	check(&tracker, a)
	a.ActiveGeneration++
	check(&tracker, a)
	for i := range 260 {
		check(&tracker, durable.Session{ID: fmt.Sprint(i)})
	}
	check(&tracker, b)
	check(&tracker, a)
}

func TestReviewActivityStorageDoesNotBlockOtherSessions(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	defer base.Close()
	createStreamSession(t, ctx, base, "blocked")
	createStreamSession(t, ctx, base, "other")
	ingestClaudeDelta(t, ctx, New(base), "blocked", 1)
	snapshot, _ := base.GetSession(ctx, "blocked")
	other, _ := base.GetSession(ctx, "other")
	store := &blockedActivityStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	var tracker ActivityTracker
	done := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(ctx, store, snapshot, time.Now()); done <- err }()
	<-store.entered
	completed := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(ctx, base, other, time.Now()); completed <- err }()
	select {
	case err := <-completed:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("unrelated session blocked behind storage IO")
	}
	close(store.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReviewCachedSnapshotDoesNotWaitForAdvancingIO(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	defer base.Close()
	createStreamSession(t, ctx, base, "shared")
	broker := New(base)
	ingestClaudeDelta(t, ctx, broker, "shared", 1)
	old, _ := base.GetSession(ctx, "shared")
	var tracker ActivityTracker
	want, err := tracker.SessionActivity(ctx, base, old, time.Unix(300, 0))
	if err != nil {
		t.Fatal(err)
	}
	ingestClaudeDelta(t, ctx, broker, "shared", 2)
	current, _ := base.GetSession(ctx, "shared")
	store := &blockedActivityStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(ctx, store, current, time.Unix(300, 0)); done <- err }()
	<-store.entered
	completed := make(chan error, 1)
	go func() {
		got, err := tracker.SessionActivity(ctx, base, old, time.Unix(300, 0))
		if err == nil && !reflect.DeepEqual(got, want) {
			err = fmt.Errorf("cached snapshot changed: %+v", got)
		}
		completed <- err
	}()
	consumed := false
	select {
	case err := <-completed:
		consumed = true
		if err != nil {
			t.Error(err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("cache read held behind storage IO for the same session")
	}
	close(store.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !consumed {
		if err := <-completed; err != nil {
			t.Error(err)
		}
	}
}

type reviewFailingActivityStore struct {
	durable.Store
	entered chan struct{}
	release chan struct{}
}

func (s *reviewFailingActivityStore) ListEvents(context.Context, durable.EventQuery) (durable.EventPage, error) {
	close(s.entered)
	<-s.release
	return durable.EventPage{}, context.DeadlineExceeded
}
func TestReviewStaleReplayFailureDoesNotEraseNewerCache(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	defer base.Close()
	createStreamSession(t, ctx, base, "failure")
	broker := New(base)
	ingestClaudeDelta(t, ctx, broker, "failure", 1)
	old, _ := base.GetSession(ctx, "failure")
	var tracker ActivityTracker
	if _, err := tracker.SessionActivity(ctx, base, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	ingestClaudeDelta(t, ctx, broker, "failure", 2)
	current, _ := base.GetSession(ctx, "failure")
	blocked := &reviewFailingActivityStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := tracker.SessionActivity(ctx, blocked, current, time.Now()); done <- err }()
	<-blocked.entered
	if _, err := tracker.SessionActivity(ctx, base, current, time.Now()); err != nil {
		close(blocked.release)
		<-done
		t.Fatal(err)
	}
	close(blocked.release)
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	unavailable := &activityStore{Store: base, fail: true}
	if _, err := tracker.SessionActivity(ctx, unavailable, current, time.Now()); err != nil {
		t.Fatalf("stale failure erased newer cache: %v", err)
	}
	if len(unavailable.cursors) != 0 {
		t.Fatal("unchanged snapshot replayed storage after stale failure")
	}
}
