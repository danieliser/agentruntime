package eventstream

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
)

// Activity is reconstructed from immutable events, including after daemon
// restart. Control traffic and stderr never refresh the provider clock.
type Activity struct {
	LastEventAt     *time.Time `json:"last_event_at"`
	IdleSeconds     float64    `json:"idle_seconds"`
	ActiveSubagents int        `json:"active_subagents"`
	RunningTurn     bool       `json:"running_turn"`
	TurnStartedAt   *time.Time `json:"turn_started_at"`
}

// ActivityTracker retains only derived metadata and cursors, never provider output.
// Its zero value is ready to use. Eviction and daemon restart reconstruct from
// immutable events; unrelated sessions never share a lock during storage IO.
type ActivityTracker struct {
	mu      sync.Mutex
	entries map[string]*activityEntry
}

type activityEntry struct {
	mu    sync.Mutex
	state activityState
}

type activityState struct {
	generation int64
	cursor     int64
	activity   Activity
	active     map[string]bool
	aliases    map[string]string
	baseline   time.Time
}

func (tracker *ActivityTracker) SessionActivity(ctx context.Context, store durable.Store, session durable.Session, now time.Time) (Activity, error) {
	tracker.mu.Lock()
	if tracker.entries == nil {
		tracker.entries = make(map[string]*activityEntry)
	}
	entry := tracker.entries[session.ID]
	if entry == nil {
		// Bound memory even when callers inspect many historical sessions.
		if len(tracker.entries) >= 256 {
			for id := range tracker.entries {
				delete(tracker.entries, id)
				break
			}
		}
		entry = &activityEntry{}
		tracker.entries[session.ID] = entry
	}
	tracker.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Activity{}, err
	}
	// Copy derived state under a short lock. Replay never owns a cache lock,
	// so an already-cached snapshot remains readable while another GET does IO.
	entry.mu.Lock()
	previous := entry.state
	state := previous
	state.active = maps.Clone(previous.active)
	state.aliases = maps.Clone(previous.aliases)
	entry.mu.Unlock()
	if state.active == nil || state.generation != session.ActiveGeneration || state.cursor > session.LastSequence {
		state = newActivityState(session)
	}
	if err := state.advance(ctx, store, session); err != nil {
		// Do not erase a newer successful replay when an older concurrent read fails.
		entry.mu.Lock()
		if entry.state.generation == previous.generation && entry.state.cursor == previous.cursor {
			entry.state = activityState{}
		}
		entry.mu.Unlock()
		return Activity{}, err
	}
	entry.mu.Lock()
	if entry.state.active == nil || state.generation > entry.state.generation ||
		(state.generation == entry.state.generation && state.cursor >= entry.state.cursor) {
		entry.state = state
	}
	entry.mu.Unlock()
	return state.view(session, now), nil
}

func SessionActivity(ctx context.Context, store durable.Store, session durable.Session, now time.Time) (Activity, error) {
	state := newActivityState(session)
	if err := state.advance(ctx, store, session); err != nil {
		return Activity{}, err
	}
	return state.view(session, now), nil
}

func newActivityState(session durable.Session) activityState {
	state := activityState{generation: session.ActiveGeneration, active: map[string]bool{}, aliases: map[string]string{}, baseline: session.CreatedAt}
	state.activity.RunningTurn = session.ActiveGeneration > 0
	return state
}

func (state *activityState) advance(ctx context.Context, store durable.Store, session durable.Session) error {
	// Never chase a moving provider tail: the session row is our snapshot boundary.
	for state.cursor < session.LastSequence {
		page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: session.ID, AfterSequence: state.cursor, Limit: int(min(1000, session.LastSequence-state.cursor))})
		if err != nil {
			return err
		}
		if len(page.Events) == 0 {
			return durable.NewError(durable.CodeEventGap, "session_activity", "snapshot tail contains missing events", nil)
		}
		for _, ev := range page.Events {
			if ev.Sequence > session.LastSequence {
				break
			}
			if ev.Sequence != state.cursor+1 {
				return durable.NewError(durable.CodeEventGap, "session_activity", "activity events are not contiguous", nil)
			}
			state.cursor = ev.Sequence
			state.apply(ev)
		}
	}
	return nil
}

func (state *activityState) apply(ev durable.Event) {
	if ev.Stream == durable.StreamProviderStdout {
		at := ev.Timestamp
		state.activity.LastEventAt = &at
		state.baseline = at
	}
	switch ev.Type {
	case "lifecycle.turn.started", "control.prompt.dispatched", "control.steer.dispatched":
		state.activity.RunningTurn = true
		at := ev.Timestamp
		state.activity.TurnStartedAt = &at
	case "turn.completed", "turn.failed":
		state.activity.RunningTurn = false
	}
	if ev.Generation == state.generation && strings.HasPrefix(ev.Type, "subagent.") {
		var p struct {
			ID     string `json:"subagent_thread_id"`
			ToolID string `json:"task_tool_use_id"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if p.ID != "" {
			if p.ToolID != "" {
				state.aliases[p.ToolID] = p.ID
				delete(state.active, p.ToolID)
			}
			if canonical := state.aliases[p.ID]; canonical != "" {
				p.ID = canonical
			}
			switch ev.Type {
			case "subagent.completed", "subagent.failed", "subagent.turn.completed", "subagent.turn.failed":
				delete(state.active, p.ID)
				delete(state.active, p.ToolID)
			case "subagent.started", "subagent.lifecycle.turn.started":
				state.active[p.ID] = true
			}
		}
	}
}

func (state activityState) view(session durable.Session, now time.Time) Activity {
	activity := state.activity
	activity.IdleSeconds = max(0, now.Sub(state.baseline).Seconds())
	activity.ActiveSubagents = len(state.active)
	if activity.TurnStartedAt == nil && session.ActiveGeneration > 0 && !session.State.Terminal() {
		at := session.CreatedAt
		activity.TurnStartedAt = &at
	}
	if session.State.Terminal() {
		activity.RunningTurn = false
		activity.ActiveSubagents = 0
	}
	return activity
}

// Forget drops a session's cached activity, for example after a purge.
func (tracker *ActivityTracker) Forget(sessionID string) {
	tracker.mu.Lock()
	delete(tracker.entries, sessionID)
	tracker.mu.Unlock()
}
