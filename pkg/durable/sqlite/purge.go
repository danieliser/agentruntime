package sqlite

import (
	"context"
	"os"

	"github.com/danieliser/agentruntime/pkg/durable"
)

const terminalStates = `('completed', 'failed', 'cancelled', 'timed_out', 'crashed', 'indeterminate')`

// PurgeSession removes one terminal session's durable rows in a single
// transaction. Deleted pages are zeroed (secure_delete) before reuse.
func (store *Store) PurgeSession(ctx context.Context, sessionID string, dryRun bool) (durable.PurgeCounts, error) {
	const op = "purge_session"
	if sessionID == "" {
		return durable.PurgeCounts{}, durable.NewError(durable.CodeInvalidArgument, op, "session ID is required", nil)
	}
	tx, err := store.begin(ctx, op)
	if err != nil {
		return durable.PurgeCounts{}, err
	}
	defer rollback(tx)
	session, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE id = ?", sessionID))
	if err != nil {
		return durable.PurgeCounts{}, err
	}
	if !session.State.Terminal() {
		return durable.PurgeCounts{}, durable.NewError(durable.CodeInvalidState, op, "only a terminal session can be purged", nil)
	}
	var counts durable.PurgeCounts
	countRows := func(query string, target *int64) error {
		return tx.QueryRowContext(ctx, query, sessionID).Scan(target)
	}
	var legacyReceipts int64
	for query, target := range map[string]*int64{
		"SELECT COUNT(*) FROM events WHERE session_id = ?":               &counts.Events,
		"SELECT COUNT(*) FROM runtime_generations WHERE session_id = ?":  &counts.Generations,
		"SELECT COUNT(*) FROM terminal_receipts WHERE session_id = ?":    &counts.Receipts,
		"SELECT COUNT(*) FROM terminal_receipts_v3 WHERE session_id = ?": &legacyReceipts,
	} {
		if err := countRows(query, target); err != nil {
			return durable.PurgeCounts{}, storageError(op, "count session rows", err)
		}
	}
	counts.Receipts += legacyReceipts
	counts.Sessions = 1
	if dryRun {
		return counts, nil
	}
	statements := []string{
		"INSERT INTO purge_authorizations (session_id) VALUES (?)",
		"DELETE FROM terminal_receipts WHERE session_id = ?",
		"DELETE FROM terminal_receipts_v3 WHERE session_id = ?",
		"DELETE FROM events WHERE session_id = ?",
		"DELETE FROM runtime_generations WHERE session_id = ?",
		"DELETE FROM sessions WHERE id = ? AND state IN " + terminalStates,
		"DELETE FROM purge_authorizations WHERE session_id = ?",
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement, sessionID); err != nil {
			return durable.PurgeCounts{}, storageError(op, "delete session rows", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return durable.PurgeCounts{}, storageError(op, "commit purge", err)
	}
	return counts, nil
}

// ReclaimSpace releases free pages. A database not yet in incremental
// auto-vacuum mode is converted and rebuilt by VACUUM, only when full is set.
func (store *Store) ReclaimSpace(ctx context.Context, full bool) (durable.ReclaimReport, error) {
	const op = "reclaim_space"
	store.mu.RLock()
	closed := store.closed
	store.mu.RUnlock()
	if closed {
		return durable.ReclaimReport{}, durable.NewError(durable.CodeStoreClosed, op, "store is closed", nil)
	}
	report := durable.ReclaimReport{Mode: "deferred", BytesBefore: store.fileBytes()}
	var autoVacuum int
	if err := store.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return report, storageError(op, "read auto_vacuum", err)
	}
	switch {
	case autoVacuum == 2:
		if _, err := store.db.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
			return report, storageError(op, "incremental vacuum", err)
		}
		report.Mode = "incremental"
	case full:
		if _, err := store.db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return report, storageError(op, "enable incremental auto_vacuum", err)
		}
		if _, err := store.db.ExecContext(ctx, "VACUUM"); err != nil {
			return report, storageError(op, "vacuum", err)
		}
		report.Mode = "vacuum"
	}
	if _, err := store.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return report, storageError(op, "checkpoint write-ahead log", err)
	}
	report.BytesAfter = store.fileBytes()
	return report, nil
}

// fileBytes is the database plus write-ahead log size on disk.
func (store *Store) fileBytes() int64 {
	var total int64
	for _, path := range []string{store.path, store.path + "-wal"} {
		if info, err := os.Stat(path); err == nil {
			total += info.Size()
		}
	}
	return total
}
