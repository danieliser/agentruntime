package sqlite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
)

func finalizeTestSession(t *testing.T, ctx context.Context, store *Store, sessionID string, lastSequence int64) {
	t.Helper()
	for _, transition := range []durable.TransitionSessionParams{
		{SessionID: sessionID, From: durable.StateCreated, To: durable.StateStarting, At: time.Unix(110, 0).UTC()},
		{SessionID: sessionID, From: durable.StateStarting, To: durable.StateRunning, At: time.Unix(111, 0).UTC()},
	} {
		if _, err := store.TransitionSession(ctx, transition); err != nil {
			t.Fatalf("transition session: %v", err)
		}
	}
	if _, err := store.TransitionGeneration(ctx, durable.TransitionGenerationParams{
		SessionID: sessionID, Generation: 1, From: durable.GenerationStarting, To: durable.GenerationRunning, At: time.Unix(111, 0).UTC(),
	}); err != nil {
		t.Fatalf("transition generation: %v", err)
	}
	exitCode := 0
	if _, err := store.FinalizeSession(ctx, durable.FinalizeSessionParams{
		From: durable.StateRunning, GenerationFrom: durable.GenerationRunning, GenerationTo: durable.GenerationExited,
		Receipt: durable.TerminalReceipt{
			SessionID: sessionID, Generation: 1, State: durable.StateCompleted, Reason: "completed",
			ExitCode: &exitCode, StartedAt: time.Unix(111, 0).UTC(), EndedAt: time.Unix(112, 0).UTC(),
			OutputHash: "sha256:output", LastSequence: lastSequence,
		},
	}); err != nil {
		t.Fatalf("finalize: %v", err)
	}
}

func TestPurgeSessionRemovesEveryRowOfTerminalSessionOnly(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "agentd.sqlite"))
	createTestHistory(t, ctx, store, "purge-me", 3)
	finalizeTestSession(t, ctx, store, "purge-me", 3)
	createTestHistory(t, ctx, store, "keep-me", 2)
	finalizeTestSession(t, ctx, store, "keep-me", 2)
	createTestHistory(t, ctx, store, "live", 1)

	if _, err := store.PurgeSession(ctx, "live", false); !durable.IsCode(err, durable.CodeInvalidState) {
		t.Fatalf("live purge error = %v, want invalid_state", err)
	}
	dry, err := store.PurgeSession(ctx, "purge-me", true)
	if err != nil {
		t.Fatal(err)
	}
	want := durable.PurgeCounts{Sessions: 1, Generations: 1, Events: 3, Receipts: 1}
	if dry != want {
		t.Fatalf("dry run counts = %+v, want %+v", dry, want)
	}
	if _, err := store.GetSession(ctx, "purge-me"); err != nil {
		t.Fatalf("dry run removed the session: %v", err)
	}
	got, err := store.PurgeSession(ctx, "purge-me", false)
	if err != nil || got != want {
		t.Fatalf("purge = %+v, %v", got, err)
	}
	for table, column := range map[string]string{"sessions": "id", "events": "session_id", "runtime_generations": "session_id", "terminal_receipts": "session_id", "terminal_receipts_v3": "session_id", "purge_authorizations": "session_id"} {
		var count int
		if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE "+column+" = 'purge-me'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s still has %d rows (%v)", table, count, err)
		}
	}
	if _, err := store.GetSession(ctx, "keep-me"); err != nil {
		t.Fatalf("other session lost: %v", err)
	}
	if err := store.CheckIntegrity(ctx); err != nil {
		t.Fatalf("integrity after purge: %v", err)
	}
	if _, err := store.PurgeSession(ctx, "purge-me", false); !durable.IsCode(err, durable.CodeNotFound) {
		t.Fatalf("second purge error = %v, want not_found", err)
	}
	// Append-only protection still holds for everything else.
	for name, statement := range map[string]string{
		"event delete":   "DELETE FROM events WHERE session_id = 'keep-me'",
		"event update":   "UPDATE events SET raw = X'00' WHERE session_id = 'keep-me'",
		"receipt delete": "DELETE FROM terminal_receipts WHERE session_id = 'keep-me'",
	} {
		if _, err := store.db.ExecContext(ctx, statement); err == nil {
			t.Errorf("%s unexpectedly succeeded", name)
		}
	}
}

func TestRewriteStoredMediaAndReclaimSpace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agentd.sqlite")
	store := openTestStore(t, path)
	image := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for len(image) < 256<<10 {
		image = append(image, byte(len(image)%233))
	}
	encoded := base64.StdEncoding.EncodeToString(image)
	createTestHistory(t, ctx, store, "media-session", 1)
	raw := []byte(`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}}`)
	for sequence := 2; sequence <= 9; sequence++ {
		if _, err := store.AppendEvent(ctx, durable.AppendEventParams{
			SchemaVersion: "1.0", EventID: "media-event-" + string(rune('0'+sequence)), SessionID: "media-session", Generation: 1,
			Timestamp: time.Unix(102+int64(sequence), 0).UTC(), Type: "message.user", Stream: durable.StreamProviderStdout,
			Payload: json.RawMessage(raw), Raw: raw,
		}); err != nil {
			t.Fatal(err)
		}
	}
	finalizeTestSession(t, ctx, store, "media-session", 9)

	report, err := store.RewriteStoredMedia(ctx, func(data []byte) ([]byte, int) { return mediaredact.Redact(data, mediaredact.ModeRecord) })
	if err != nil {
		t.Fatal(err)
	}
	if report.Sessions != 1 || report.Events != 8 || report.Payloads != 8 {
		t.Fatalf("report = %+v", report)
	}
	page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: "media-session"})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range page.Events {
		if bytes.Contains(event.Raw, []byte(encoded[:64])) || strings.Contains(string(event.Payload), encoded[:64]) {
			t.Fatalf("event %d still holds media", event.Sequence)
		}
	}
	again, err := store.RewriteStoredMedia(ctx, func(data []byte) ([]byte, int) { return mediaredact.Redact(data, mediaredact.ModeRecord) })
	if err != nil || again.Events != 0 {
		t.Fatalf("second rewrite = %+v, %v", again, err)
	}

	reclaim, err := store.ReclaimSpace(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if reclaim.Mode != "vacuum" || reclaim.BytesAfter >= reclaim.BytesBefore/2 {
		t.Fatalf("reclaim = %+v", reclaim)
	}
	if _, err := store.PurgeSession(ctx, "media-session", false); err != nil {
		t.Fatal(err)
	}
	incremental, err := store.ReclaimSpace(ctx, false)
	if err != nil || incremental.Mode != "incremental" {
		t.Fatalf("incremental reclaim = %+v, %v", incremental, err)
	}
	if err := store.CheckIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}
