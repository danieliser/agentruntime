package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
	durablememory "github.com/danieliser/agentruntime/pkg/durable/memory"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

// syntheticFrame is generated PNG-signed filler: it sniffs as an image but
// depicts nothing.
func syntheticFrame(size int) []byte {
	frame := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for len(frame) < size {
		frame = append(frame, byte((len(frame)*7)%251))
	}
	return frame
}

// mediaClaudeFixtureAgent emits Claude stream-json carrying an image the way
// Claude Code reports a Read of an image file: a tool_result image block plus
// tool_use_result.file.base64. It also writes a data URL to stderr. It waits
// for gate so the test can place a provider transcript first.
type mediaClaudeFixtureAgent struct {
	gate    string
	encoded string
}

func (*mediaClaudeFixtureAgent) Name() string { return "claude" }

func (fixture *mediaClaudeFixtureAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	user := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_frame","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + fixture.encoded + `"}}]}]},"tool_use_result":{"type":"image","file":{"base64":"` + fixture.encoded + `","type":"image/png","originalSize":4096}}}`
	return []string{"/bin/sh", "-c", `IFS= read -r prompt
while [ ! -f "$1" ]; do sleep 0.02; done
printf '%s\n' '{"type":"system","subtype":"init","session_id":"claude-media-session"}' "$2" '{"type":"assistant","message":{"content":[{"type":"text","text":"no nudity"}]}}' '{"type":"result","subtype":"success","is_error":false,"result":"done"}'
printf '%s\n' "$3" >&2`, "--", fixture.gate, user, "frame preview data:image/png;base64," + fixture.encoded}, nil
}

func (*mediaClaudeFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }

type mediaTestServer struct {
	*httptest.Server
	server  *Server
	store   *durablesqlite.Store
	dataDir string
}

func newMediaTestServer(t *testing.T, fixture agent.Agent) *mediaTestServer {
	t.Helper()
	dataDir := t.TempDir()
	store, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(fixture)
	registry.Register(&sleepAgent{})
	manager := session.NewManager()
	t.Cleanup(manager.ShutdownAll)
	server := NewServer(manager, &countingRuntime{Runtime: runtime.NewLocalRuntime(), count: &atomic.Int32{}}, registry, ServerConfig{
		DataDir: dataDir, LogDir: filepath.Join(dataDir, "logs"),
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	t.Cleanup(httpServer.Close)
	return &mediaTestServer{Server: httpServer, server: server, store: store, dataDir: dataDir}
}

// filesContaining returns every file under root whose bytes contain needle.
func filesContaining(t *testing.T, root string, needle []byte) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, needle) {
			hits = append(hits, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func TestMediaNeverReachesStoredFilesOrDatabase(t *testing.T) {
	frame := syntheticFrame(4096)
	encoded := base64.StdEncoding.EncodeToString(frame)
	gate := filepath.Join(t.TempDir(), "go")
	ts := newMediaTestServer(t, &mediaClaudeFixtureAgent{gate: gate, encoded: encoded})

	response := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "media-redaction", "agent": "claude", "runtime": "test", "prompt": "check frame",
	})
	defer response.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	sessionID := created.Data.SessionID
	if sessionID == "" {
		t.Fatalf("create failed: status %d", response.StatusCode)
	}

	// A provider transcript and an image file inside the provider home
	// AgentD made, as Claude Code would leave them.
	transcript := filepath.Join(ts.dataDir, "claude-sessions", sessionID, "projects", "-workspace", "claude-media-session.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_frame","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}]}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(ts.dataDir, "claude-sessions", sessionID, "image-cache", "frame.png")
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, frame, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForDurableTerminal(t, ts.store, sessionID)
	waitForFileGone(t, cached)

	// Nothing under the data directory, database and WAL included, holds the
	// payload in base64 or as raw bytes.
	if err := ts.store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, needle := range [][]byte{[]byte(encoded[1000:1064]), frame[2000:2064]} {
		if hits := filesContaining(t, ts.dataDir, needle); len(hits) > 0 {
			t.Fatalf("media payload stored in %v", hits)
		}
	}
	reopened, err := durablesqlite.Open(filepath.Join(ts.dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	page, err := reopened.ListEvents(context.Background(), durable.EventQuery{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	markers := 0
	for _, event := range page.Events {
		markers += strings.Count(string(event.Raw), mediaredact.MarkerPrefix) + strings.Count(string(event.Raw), mediaredact.MarkerSourceType)
	}
	if markers < 3 {
		t.Fatalf("stored events carry %d markers, want the image block, tool_use_result and stderr data URL", markers)
	}
	logged, err := os.ReadFile(filepath.Join(ts.dataDir, "logs", sessionID+".ndjson"))
	if err != nil || !bytes.Contains(logged, []byte(mediaredact.MarkerSourceType)) {
		t.Fatalf("diagnostic log lacks the marker (err %v)", err)
	}
	redacted, err := os.ReadFile(transcript)
	if err != nil || !bytes.Contains(redacted, []byte(`{"type":"text","text":"[image redacted by AgentD: image/png, 4096 bytes`)) {
		t.Fatalf("transcript not redacted to a resumable placeholder: %s (%v)", redacted, err)
	}
}

func waitForFileGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not removed", path)
}

func TestPurgeSessionRemovesEveryStoredTrace(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ts := newMediaTestServer(t, &mediaClaudeFixtureAgent{gate: gate, encoded: base64.StdEncoding.EncodeToString(syntheticFrame(1024))})
	response := postV1Session(t, ts.URL, map[string]any{"idempotency_key": "purge-me", "agent": "claude", "runtime": "test", "prompt": "check"})
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	response.Body.Close()
	sessionID := created.Data.SessionID
	waitForDurableTerminal(t, ts.store, sessionID)
	checkpoint := filepath.Join(ts.dataDir, "plugins", "opentraces", "checkpoints", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(checkpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkpoint, []byte(`{"sequence":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(ts.dataDir, "logs", sessionID+".ndjson")
	if _, err := os.Stat(logFile); err != nil {
		t.Fatalf("fixture log missing: %v", err)
	}

	live := postV1Session(t, ts.URL, map[string]any{"idempotency_key": "still-running", "agent": "sleep-test", "runtime": "test", "prompt": "wait"})
	var liveCreated struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, live.Body, &liveCreated)
	live.Body.Close()
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+liveCreated.Data.SessionID, nil, nil); status != http.StatusConflict {
		t.Fatalf("live purge status = %d, want 409", status)
	}

	var dry struct {
		Data purgeResponse `json:"data"`
	}
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sessionID+"?dry_run=true", nil, &dry); status != http.StatusOK {
		t.Fatalf("dry run status = %d", status)
	}
	if dry.Data.Sessions[0].Status != purgeStatusWouldPurge || dry.Data.Sessions[0].Records.Events == 0 || len(dry.Data.Sessions[0].Files) < 3 {
		t.Fatalf("dry run = %+v", dry.Data.Sessions[0])
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Fatalf("dry run removed a file: %v", err)
	}

	var purged struct {
		Data purgeResponse `json:"data"`
	}
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sessionID, nil, &purged); status != http.StatusOK {
		t.Fatalf("purge status = %d", status)
	}
	report := purged.Data.Sessions[0]
	if report.Status != purgeStatusPurged || report.Records.Sessions != 1 || report.Records.Receipts != 1 {
		t.Fatalf("purge report = %+v", report)
	}
	if purged.Data.Reclaim == nil {
		t.Fatalf("no reclaim report: %+v", purged.Data)
	}
	for _, path := range []string{logFile, checkpoint, filepath.Join(ts.dataDir, "claude-sessions", sessionID)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survived the purge: %v", path, err)
		}
	}
	if _, err := ts.store.GetSession(context.Background(), sessionID); !durable.IsCode(err, durable.CodeNotFound) {
		t.Fatalf("durable session survived: %v", err)
	}
	if hits := filesContaining(t, ts.dataDir, []byte(sessionID)); len(hits) > 0 {
		for _, hit := range hits {
			if !strings.HasSuffix(hit, "agentd.sqlite") && !strings.HasSuffix(hit, "-wal") {
				t.Fatalf("session ID still referenced by %s", hit)
			}
		}
	}
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sessionID, nil, nil); status != http.StatusNotFound {
		t.Fatalf("second purge status = %d, want 404", status)
	}
	if status := purgeRequestStatus(t, http.MethodDelete, ts.URL+"/api/v1/sessions/..%2Fetc", nil, nil); status != http.StatusBadRequest && status != http.StatusNotFound {
		t.Fatalf("traversal purge status = %d", status)
	}

	var bulk struct {
		Data purgeResponse `json:"data"`
	}
	body := map[string]any{"ids": []string{liveCreated.Data.SessionID, "00000000-0000-4000-8000-000000000000"}, "dry_run": true}
	if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", body, &bulk); status != http.StatusOK {
		t.Fatalf("bulk status = %d", status)
	}
	if bulk.Data.Conflicts != 1 || bulk.Data.NotFound != 1 {
		t.Fatalf("bulk = %+v", bulk.Data)
	}
	for _, invalid := range []map[string]any{{}, {"ids": []string{"a"}, "before": "2026-01-01T00:00:00Z"}, {"before": "yesterday"}, {"ids": []string{"../x"}}} {
		if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", invalid, nil); status != http.StatusBadRequest {
			t.Fatalf("invalid request %v status = %d", invalid, status)
		}
	}
}

func TestPurgeBeforeSweepsOldSessionsAndOrphanLogs(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ts := newMediaTestServer(t, &mediaClaudeFixtureAgent{gate: gate, encoded: base64.StdEncoding.EncodeToString(syntheticFrame(1024))})
	response := postV1Session(t, ts.URL, map[string]any{"idempotency_key": "old-one", "agent": "claude", "runtime": "test", "prompt": "check"})
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	response.Body.Close()
	waitForDurableTerminal(t, ts.store, created.Data.SessionID)
	orphan := filepath.Join(ts.dataDir, "logs", "99999999-9999-4999-8999-999999999999.ndjson")
	if err := os.WriteFile(orphan, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(ts.dataDir, "logs", "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Data purgeResponse `json:"data"`
	}
	body := map[string]any{"before": time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}
	if status := purgeRequestStatus(t, http.MethodPost, ts.URL+"/api/v1/sessions/purge", body, &result); status != http.StatusOK {
		t.Fatalf("before purge status = %d", status)
	}
	if result.Data.Purged != 1 || len(result.Data.Orphans) != 1 {
		t.Fatalf("before purge = %+v", result.Data)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan log kept")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("unrelated file removed")
	}
}

func purgeRequestStatus(t *testing.T, method, url string, body any, target any) int {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if target != nil {
		if err := json.NewDecoder(response.Body).Decode(target); err != nil {
			t.Fatalf("decode %s %s: %v", method, url, err)
		}
	}
	return response.StatusCode
}

func TestPortableResumeExportRedactsMediaOnCopyOut(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(syntheticFrame(2048))
	transcript := []byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + encoded + `"}]}}` + "\n")
	var providerState bytes.Buffer
	providerState.Write(testProviderStateTar(t, "rollout/thread.jsonl", transcript))
	rt := &portableStateAPIRuntime{providerState: providerState.Bytes()}
	store := durablememory.New()
	manager := session.NewManager()
	dataDir := t.TempDir()
	server := NewServer(manager, rt, agent.NewRegistry(), ServerConfig{DataDir: dataDir, LogDir: filepath.Join(dataDir, "logs"), DurableStore: store})
	t.Cleanup(manager.ShutdownAll)
	sessionID := createPortableStateTestSession(t, store)
	active := newActiveNativeSession(nil)
	active.lease = newNativeContainerLease(time.Hour, nil)
	active.lease.TurnCompleted()
	server.native[sessionID] = active

	id, _, err := server.createPortableResumeState(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if hits := filesContaining(t, dataDir, []byte(encoded[500:564])); len(hits) > 0 {
		t.Fatalf("resume bundle holds media: %v", hits)
	}
	var restored bytes.Buffer
	if err := server.resumeStates.Import(context.Background(), id, func(_ context.Context, reader io.Reader) error {
		_, err := restored.ReadFrom(reader)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(restored.Bytes(), []byte(`"type":"input_text","text":"[image redacted by AgentD: image/png, 2048 bytes`)) {
		t.Fatalf("restored provider state lacks the placeholder")
	}
}
