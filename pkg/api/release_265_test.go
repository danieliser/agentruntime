package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/durable"
	"testing"
)

func TestTaggedPurgeDryRunSelectsOnlyMatchingSessions(t *testing.T) {
	ts := newPurgeFixtureServer(t)
	tagged := createTerminalMediaSession(t, ts, "tagged", map[string]any{"tags": map[string]string{"sample": "true"}})
	createTerminalMediaSession(t, ts, "untagged", nil)
	var result struct {
		Data purgeResponse `json:"data"`
	}
	status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", map[string]any{"tag": "sample", "dry_run": true}, &result)
	if status != http.StatusOK || len(result.Data.Sessions) != 1 || result.Data.Sessions[0].SessionID != tagged || result.Data.Sessions[0].Status != purgeStatusWouldPurge {
		t.Fatalf("status=%d result=%+v", status, result.Data)
	}
}

func TestSessionFilesMediaAndOutputAccess(t *testing.T) {
	frame := syntheticFrame(4096)
	encoded := base64.StdEncoding.EncodeToString(frame)
	gate := filepath.Join(t.TempDir(), "go")
	ts := newMediaTestServer(t, &mediaClaudeFixtureAgent{gate: gate, encoded: encoded})
	ts.server.persistMedia = true
	ts.server.eventBroker.SetPersistMedia(true)
	ts.server.eventBroker.SetMediaDirectory(ts.dataDir)
	ts.server.authEnabled = true
	ts.server.authTokenHash = sha256.Sum256([]byte("fixture-token"))

	send := func(method, path, body string, auth bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth {
			req.Header.Set("Authorization", "Bearer fixture-token")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	resp := send("POST", "/api/v1/sessions", `{"idempotency_key":"media-files","agent":"claude","runtime":"test","prompt":"check"}`, true)
	if resp.StatusCode >= 300 {
		t.Fatalf("admission status %d", resp.StatusCode)
	}
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, resp.Body, &created)
	id := created.Data.SessionID
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForDurableTerminal(t, ts.store, id)

	root := ts.server.sessionFilesDir(id)
	files, err := os.ReadDir(filepath.Join(root, "media"))
	if err != nil || len(files) != 1 {
		t.Fatalf("media files=%v err=%v", files, err)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(frame))
	prefix := "/api/v1/sessions/" + id
	assertDownload := func(path string, want []byte) {
		t.Helper()
		resp := send("GET", prefix+path, "", true)
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || !bytes.Equal(raw, want) {
			t.Fatalf("download %s: status=%d bytes=%d err=%v", path, resp.StatusCode, len(raw), err)
		}
	}
	for _, route := range []string{"/files", "/files/nested/result.txt", "/media/" + sha} {
		if resp := send("GET", prefix+route, "", false); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status=%d", route, resp.StatusCode)
		}
	}
	assertDownload("/media/"+sha, frame)
	page, err := ts.store.ListEvents(context.Background(), durable.EventQuery{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	assertReferences := func(label string, data []byte) {
		t.Helper()
		if !bytes.Contains(data, []byte("media/"+sha)) || bytes.Contains(data, []byte(encoded)) {
			t.Fatalf("%s does not reference external media", label)
		}
	}
	var raw, payload []byte
	for _, event := range page.Events {
		raw = append(raw, event.Raw...)
		payload = append(payload, event.Payload...)
	}
	assertReferences("durable native record", raw)
	assertReferences("durable event payload", payload)
	logged, err := os.ReadFile(filepath.Join(ts.dataDir, "logs", id+".ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	assertReferences("diagnostic transcript", logged)

	outputDir := filepath.Join(root, "outputs")
	if err := os.MkdirAll(filepath.Join(outputDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outputDir, "nested", "result.txt"), []byte("a result"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "media", sha), filepath.Join(outputDir, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "media"), filepath.Join(outputDir, "escaped")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "media", sha), filepath.Join(outputDir, "linked")); err != nil {
		t.Fatal(err)
	}
	assertDownload("/files/nested/result.txt", []byte("a result"))
	list := send("GET", prefix+"/files", "", true)
	var envelope struct {
		Data []schema.SessionFile `json:"data"`
	}
	decodeJSON(t, list.Body, &envelope)
	if list.StatusCode != 200 || len(envelope.Data) != 1 || envelope.Data[0].Path != "nested/result.txt" {
		t.Fatalf("list status=%d data=%v", list.StatusCode, envelope.Data)
	}
	for _, route := range []string{"/files/outside", "/files/linked", "/files/escaped/" + sha, "/files/%2e%2e/media/" + sha, "/files/nested%5c..%5cresult.txt"} {
		if resp := send("GET", prefix+route, "", true); resp.StatusCode < 400 {
			t.Fatalf("unsafe path %q accepted: %d", route, resp.StatusCode)
		}
	}
}

func TestAutomaticRetentionDryRunAndSizePreserveActiveSessions(t *testing.T) {
	ts := newPurgeFixtureServer(t)
	old := createTerminalMediaSession(t, ts, "retention-old", nil)
	newer := createTerminalMediaSession(t, ts, "retention-newer", nil)
	ctx := context.Background()
	active, err := ts.store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: "retention-running", IdempotencyKey: "retention-running", RequestHash: "fixture",
		RequestManifest: []byte(`{}`), Agent: "claude", Runtime: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range [][2]durable.SessionState{{durable.StateCreated, durable.StateStarting}, {durable.StateStarting, durable.StateRunning}} {
		if _, err := ts.store.TransitionSession(ctx, durable.TransitionSessionParams{SessionID: active.Session.ID, From: transition[0], To: transition[1]}); err != nil {
			t.Fatal(err)
		}
	}
	oldDir := ts.server.sessionFilesDir(old)
	if err := os.WriteFile(filepath.Join(oldDir, "outputs", "large.txt"), bytes.Repeat([]byte("x"), 16<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(24 * time.Hour)
	off, err := ts.server.runRetention(ctx, RetentionConfig{}, now)
	if err != nil || off.Purged != 0 {
		t.Fatalf("retention disabled: %+v %v", off, err)
	}
	dry, err := ts.server.runRetention(ctx, RetentionConfig{MaxAge: time.Hour, DryRun: true}, now)
	if err != nil || dry.Purged != 2 || dry.Sessions[0].Status != purgeStatusWouldPurge {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatal(err)
	}

	sizes, err := ts.store.FinishedSessionStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	capBytes := sizes[newer]
	for _, path := range ts.server.sessionPurgePaths(newer) {
		capBytes += pathBytes(path)
	}
	real, err := ts.server.runRetention(ctx, RetentionConfig{MaxBytes: capBytes}, now)
	if err != nil || real.Purged != 1 || real.Sessions[0].SessionID != old || real.Sessions[0].Status != purgeStatusPurged {
		t.Fatalf("size run: %+v %v", real, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("purged session output: %v", err)
	}
	ageRun, err := ts.server.runRetention(ctx, RetentionConfig{MaxAge: time.Hour}, now)
	if err != nil || ageRun.Purged != 1 || ageRun.Sessions[0].SessionID != newer {
		t.Fatalf("age run: %+v %v", ageRun, err)
	}
	if stored, err := ts.store.GetSession(ctx, active.Session.ID); err != nil || stored.State != durable.StateRunning {
		t.Fatalf("active session changed: %+v %v", stored, err)
	}
}
