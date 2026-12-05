package memory

import (
	"context"

	"github.com/danieliser/agentruntime/pkg/durable"
)

// PurgeSession removes one terminal session's records, mirroring the SQLite
// store's contract.
func (store *Store) PurgeSession(ctx context.Context, sessionID string, dryRun bool) (durable.PurgeCounts, error) {
	const op = "purge_session"
	if err := checkContext(ctx); err != nil {
		return durable.PurgeCounts{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return durable.PurgeCounts{}, durable.NewError(durable.CodeStoreClosed, op, "store is closed", nil)
	}
	session, ok := store.sessions[sessionID]
	if !ok {
		return durable.PurgeCounts{}, durable.NewError(durable.CodeNotFound, op, "session not found", nil)
	}
	if !session.State.Terminal() {
		return durable.PurgeCounts{}, durable.NewError(durable.CodeInvalidState, op, "only a terminal session can be purged", nil)
	}
	counts := durable.PurgeCounts{Sessions: 1, Generations: int64(len(store.generations[sessionID])), Events: int64(len(store.events[sessionID]))}
	for key := range store.receipts {
		if key.sessionID == sessionID {
			counts.Receipts++
		}
	}
	if dryRun {
		return counts, nil
	}
	for _, event := range store.events[sessionID] {
		delete(store.eventByID, event.EventID)
	}
	for _, generation := range store.generations[sessionID] {
		delete(store.containerIDs, generation.ContainerID)
	}
	for key := range store.receipts {
		if key.sessionID == sessionID {
			delete(store.receipts, key)
		}
	}
	delete(store.events, sessionID)
	delete(store.generations, sessionID)
	delete(store.sessionByKey, session.IdempotencyKey)
	delete(store.sessions, sessionID)
	return counts, nil
}
