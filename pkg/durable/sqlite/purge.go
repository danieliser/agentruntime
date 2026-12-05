package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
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

// RewriteStoredMedia rewrites every stored event whose raw bytes or payload
// redact changes. Each session is rewritten in its own transaction.
func (store *Store) RewriteStoredMedia(ctx context.Context, redact func([]byte) ([]byte, int)) (durable.StoredMediaReport, error) {
	const op = "rewrite_stored_media"
	var report durable.StoredMediaReport
	sessions, err := store.ListSessions(ctx)
	if err != nil {
		return report, err
	}
	for _, session := range sessions {
		events, payloads, err := store.rewriteSessionMedia(ctx, session.ID, redact)
		if err != nil {
			return report, err
		}
		if events > 0 {
			report.Sessions++
			report.Events += events
			report.Payloads += payloads
		}
	}
	if err := store.CheckIntegrity(ctx); err != nil && !durable.IsCode(err, durable.CodeWakeRecoveryRequired) {
		return report, durable.NewError(durable.CodeIndeterminate, op, "integrity check after media rewrite", err)
	}
	return report, nil
}

type mediaRewrite struct {
	sequence int64
	raw      []byte
	payload  []byte
}

func (store *Store) rewriteSessionMedia(ctx context.Context, sessionID string, redact func([]byte) ([]byte, int)) (int64, int64, error) {
	const op = "rewrite_session_media"
	tx, err := store.begin(ctx, op)
	if err != nil {
		return 0, 0, err
	}
	defer rollback(tx)
	var rewrites []mediaRewrite
	var payloads int64
	after := int64(0)
	for {
		rows, err := tx.QueryContext(ctx, "SELECT sequence, raw, payload_json FROM events WHERE session_id = ? AND sequence > ? ORDER BY sequence LIMIT 500", sessionID, after)
		if err != nil {
			return 0, 0, storageError(op, "query events", err)
		}
		read := 0
		for rows.Next() {
			var sequence int64
			var raw, payload []byte
			if err := rows.Scan(&sequence, &raw, &payload); err != nil {
				_ = rows.Close()
				return 0, 0, storageError(op, "scan event", err)
			}
			read++
			after = sequence
			newRaw, rawCount := redact(raw)
			newPayload, payloadCount := payload, 0
			if payload != nil {
				newPayload, payloadCount = redact(payload)
			}
			if rawCount+payloadCount > 0 {
				payloads += int64(max(rawCount, payloadCount))
				rewrites = append(rewrites, mediaRewrite{sequence: sequence, raw: append([]byte(nil), newRaw...), payload: append([]byte(nil), newPayload...)})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, 0, storageError(op, "iterate events", err)
		}
		if err := rows.Close(); err != nil {
			return 0, 0, storageError(op, "close event rows", err)
		}
		if read == 0 {
			break
		}
	}
	if len(rewrites) == 0 {
		return 0, 0, nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO media_redaction_authorizations (session_id) VALUES (?)", sessionID); err != nil {
		return 0, 0, storageError(op, "authorize media rewrite", err)
	}
	for _, rewrite := range rewrites {
		digest := sha256.Sum256(rewrite.raw)
		var payload any
		if len(rewrite.payload) > 0 {
			payload = string(rewrite.payload)
		}
		result, err := tx.ExecContext(ctx, "UPDATE events SET raw = ?, raw_sha256 = ?, payload_json = ? WHERE session_id = ? AND sequence = ?",
			rewrite.raw, "sha256:"+hex.EncodeToString(digest[:]), payload, sessionID, rewrite.sequence)
		if err != nil {
			return 0, 0, storageError(op, "rewrite event", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return 0, 0, storageError(op, "rewrite event", errors.Join(err, sql.ErrNoRows))
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM media_redaction_authorizations WHERE session_id = ?", sessionID); err != nil {
		return 0, 0, storageError(op, "close media rewrite authorization", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, storageError(op, "commit media rewrite", err)
	}
	return int64(len(rewrites)), payloads, nil
}
