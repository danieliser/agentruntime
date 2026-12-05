package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/chat"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

func createTerminalMediaSession(t *testing.T, ts *mediaTestServer, key string, extra map[string]any) string {
	t.Helper()
	body := map[string]any{"idempotency_key": key, "agent": "claude", "runtime": "test", "prompt": "check"}
	for name, value := range extra {
		body[name] = value
	}
	response := postV1Session(t, ts.URL, body)
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		t.Fatalf("create %s status = %d", key, response.StatusCode)
	}
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	waitForDurableTerminal(t, ts.store, created.Data.SessionID)
	return created.Data.SessionID
}

func newPurgeFixtureServer(t *testing.T) *mediaTestServer {
	gate := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return newMediaTestServer(t, &mediaClaudeFixtureAgent{gate: gate, encoded: base64.StdEncoding.EncodeToString(syntheticFrame(512))})
}

func TestPurgeRefusesAncestorOfUnpurgedResumedSession(t *testing.T) {
	ts := newPurgeFixtureServer(t)
	root := createTerminalMediaSession(t, ts, "lineage-root", nil)
	child := createTerminalMediaSession(t, ts, "lineage-child", map[string]any{"resume_session": root})

	var alone struct {
		Data purgeResponse `json:"data"`
	}
	if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", map[string]any{"ids": []string{root}}, &alone); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if alone.Data.Conflicts != 1 || alone.Data.Sessions[0].Status != purgeStatusConflict {
		t.Fatalf("ancestor purged alone: %+v", alone.Data)
	}
	if _, err := ts.store.GetSession(context.Background(), root); err != nil {
		t.Fatalf("ancestor record removed: %v", err)
	}
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+root, nil, nil); status != http.StatusConflict {
		t.Fatalf("single ancestor purge status = %d, want 409", status)
	}

	var together struct {
		Data purgeResponse `json:"data"`
	}
	if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", map[string]any{"ids": []string{root, child}}, &together); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if together.Data.Purged != 2 || together.Data.Conflicts != 0 {
		t.Fatalf("lineage purge = %+v", together.Data)
	}
}

func TestPurgeRefusesSessionReferencedByChat(t *testing.T) {
	ts := newPurgeFixtureServer(t)
	id := createTerminalMediaSession(t, ts, "chat-owned", nil)
	registry, err := chat.NewRegistry(ts.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Save(&chat.ChatRecord{Name: "review", SessionChain: []string{id}, CurrentSession: id}); err != nil {
		t.Fatal(err)
	}
	ts.server.chatRegistry = registry
	var result struct {
		Data purgeResponse `json:"data"`
	}
	if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", map[string]any{"ids": []string{id}}, &result); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if result.Data.Conflicts != 1 {
		t.Fatalf("chat session purged: %+v", result.Data)
	}
}

func TestPurgeKeepsRecordWhenSessionRuntimeIsUnavailable(t *testing.T) {
	ts := newPurgeFixtureServer(t)
	id := createTerminalMediaSession(t, ts, "runtime-gone", nil)
	// The same data directory served by a daemon without the "test" runtime.
	manager := session.NewManager()
	t.Cleanup(manager.ShutdownAll)
	other := NewServer(manager, runtime.NewLocalRuntime(), agent.NewRegistry(), ServerConfig{
		DataDir: ts.dataDir, LogDir: filepath.Join(ts.dataDir, "logs"),
		DurableStore: ts.store, EventBroker: eventstream.New(ts.store),
	})
	response, err := other.purgeSessions(context.Background(), []string{id}, time.Time{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if response.Failed != 1 || response.Sessions[0].Status != purgeStatusFailed {
		t.Fatalf("purge without runtime = %+v", response)
	}
	if _, err := ts.store.GetSession(context.Background(), id); durable.IsCode(err, durable.CodeNotFound) {
		t.Fatal("record deleted although its runtime objects could not be removed")
	}
}
