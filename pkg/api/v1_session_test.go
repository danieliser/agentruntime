package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
	durablememory "github.com/danieliser/agentruntime/pkg/durable/memory"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
	"github.com/gorilla/websocket"
)

func TestV1CreateSessionIsConcurrentAndRestartIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentd.sqlite")
	store, err := durablesqlite.Open(path)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	body := map[string]any{
		"idempotency_key": "job-v1-idempotent",
		"agent":           "sleep-test", "runtime": "test", "prompt": "run once",
	}

	const requests = 16
	type result struct {
		status int
		id     string
		err    error
	}
	encodedBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal concurrent request: %v", err)
	}
	results := make(chan result, requests)
	var wait sync.WaitGroup
	for range requests {
		wait.Add(1)
		go func() {
			defer wait.Done()
			resp, err := http.Post(ts.URL+"/api/v1/sessions", "application/json", bytes.NewReader(encodedBody))
			if err != nil {
				results <- result{err: err}
				return
			}
			defer resp.Body.Close()
			var envelope struct {
				Data struct {
					SessionID string `json:"session_id"`
				} `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
				results <- result{err: err}
				return
			}
			results <- result{status: resp.StatusCode, id: envelope.Data.SessionID}
		}()
	}
	wait.Wait()
	close(results)
	created := 0
	var sessionID string
	for got := range results {
		if got.err != nil {
			t.Fatalf("concurrent create: %v", got.err)
		}
		if got.status == http.StatusCreated {
			created++
		} else if got.status != http.StatusOK {
			t.Fatalf("duplicate status = %d, want 200/201", got.status)
		}
		if sessionID == "" {
			sessionID = got.id
		}
		if got.id == "" || got.id != sessionID {
			t.Fatalf("duplicate session ID = %q, want %q", got.id, sessionID)
		}
	}
	if created != 1 || counter.Load() != 1 {
		t.Fatalf("created responses=%d spawn count=%d, want 1/1", created, counter.Load())
	}
	stored, err := store.GetSession(context.Background(), sessionID)
	if err != nil || stored.State != durable.StateRunning || stored.ActiveGeneration != 1 {
		t.Fatalf("active durable session = %+v err=%v", stored, err)
	}
	generation, err := store.GetGeneration(context.Background(), sessionID, 1)
	if err != nil || generation.Runtime != "test" || generation.ContainerID == "" || generation.State != durable.GenerationRunning {
		t.Fatalf("active durable generation = %+v err=%v", generation, err)
	}

	ts.Close()
	ts.manager.ShutdownAll()
	waitForDurableTerminal(t, store, sessionID)
	if err := store.Close(); err != nil {
		t.Fatalf("close durable store: %v", err)
	}
	reopened, err := durablesqlite.Open(path)
	if err != nil {
		t.Fatalf("reopen durable store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	ts = newV1SessionTestServer(t, reopened, counter)
	resp := postV1Session(t, ts.URL, body)
	defer resp.Body.Close()
	var replay struct {
		Data struct {
			SessionID string `json:"session_id"`
		} `json:"data"`
	}
	decodeJSON(t, resp.Body, &replay)
	if resp.StatusCode != http.StatusOK || replay.Data.SessionID != sessionID || counter.Load() != 1 {
		t.Fatalf("restart duplicate: status=%d id=%q spawn=%d", resp.StatusCode, replay.Data.SessionID, counter.Load())
	}
	inspect := get(t, ts.Server, "/api/v1/sessions/"+sessionID)
	defer inspect.Body.Close()
	var inspected struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, inspect.Body, &inspected)
	if inspect.StatusCode != http.StatusOK || inspected.Data.SessionID != sessionID || !inspected.Data.State.Terminal() || inspected.Data.Generation != 1 {
		t.Fatalf("durable inspect: status=%d data=%+v", inspect.StatusCode, inspected.Data)
	}
}

func TestV1CreateSessionChecksRuntimeBeforeDurableAdmission(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&sleepAgent{})
	runtimeUnavailable := &admissionTestRuntime{admissionErr: fmt.Errorf("docker executable unavailable")}
	server := NewServer(session.NewManager(), runtimeUnavailable, registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()

	response := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-runtime-unavailable", "agent": "sleep-test", "runtime": "test", "prompt": "never admit",
	})
	defer response.Body.Close()
	var failure struct {
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, response.Body, &failure)
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unavailable runtime status=%d, want 503", response.StatusCode)
	}
	if failure.Error.Code != durable.CodeRuntimeUnavailable {
		t.Fatalf("unavailable runtime error=%+v, want %s", failure.Error, durable.CodeRuntimeUnavailable)
	}
	sessions, err := store.ListSessions(context.Background())
	if err != nil || len(sessions) != 0 {
		t.Fatalf("unavailable runtime durably admitted sessions=%+v err=%v", sessions, err)
	}
}

func TestHealthFailsWhenRegisteredRuntimeIsNotReady(t *testing.T) {
	runtimeUnavailable := &admissionTestRuntime{admissionErr: fmt.Errorf("configured image is absent")}
	server := NewServer(session.NewManager(), runtimeUnavailable, agent.DefaultRegistry())
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()

	response, err := http.Get(httpServer.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var health struct {
		Status   string            `json:"status"`
		Runtimes map[string]string `json:"runtime_status"`
	}
	decodeJSON(t, response.Body, &health)
	if response.StatusCode != http.StatusServiceUnavailable || health.Status != "error" || health.Runtimes["test"] != "unavailable" {
		t.Fatalf("unready health status=%d body=%+v", response.StatusCode, health)
	}
}

func TestV1DuplicateCreateDoesNotRequireRuntimeToRemainAvailable(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&sleepAgent{})
	rt := &admissionTestRuntime{spawnErr: fmt.Errorf("first spawn fails after admission")}
	server := NewServer(session.NewManager(), rt, registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	body := map[string]any{
		"idempotency_key": "job-replay-while-unavailable", "agent": "sleep-test", "runtime": "test", "prompt": "same request",
	}
	first := postV1Session(t, httpServer.URL, body)
	defer first.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, first.Body, &created)
	if first.StatusCode != http.StatusCreated || created.Data.SessionID == "" || created.Data.State != durable.StateFailed {
		t.Fatalf("first admitted failure status=%d data=%+v", first.StatusCode, created.Data)
	}
	rt.admissionErr = fmt.Errorf("runtime now unavailable")
	repeat := postV1Session(t, httpServer.URL, body)
	defer repeat.Body.Close()
	var replay struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, repeat.Body, &replay)
	if repeat.StatusCode != http.StatusOK || replay.Data.SessionID != created.Data.SessionID || replay.Data.State != durable.StateFailed {
		t.Fatalf("unavailable duplicate status=%d data=%+v", repeat.StatusCode, replay.Data)
	}
}

func TestV1CreateSessionReturnsTerminalIdentityWhenSpawnFailsAfterAdmission(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&sleepAgent{})
	runtimeFailure := &admissionTestRuntime{spawnErr: fmt.Errorf("runtime disappeared after admission")}
	server := NewServer(session.NewManager(), runtimeFailure, registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()

	response := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-spawn-failed", "agent": "sleep-test", "runtime": "test", "prompt": "admit then fail",
	})
	defer response.Body.Close()
	var envelope struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &envelope)
	if response.StatusCode != http.StatusCreated || envelope.Data.SessionID == "" || envelope.Data.State != durable.StateFailed || envelope.Data.Generation != 1 {
		t.Fatalf("spawn failure response status=%d data=%+v", response.StatusCode, envelope.Data)
	}
	receipt, err := store.GetTerminalReceipt(context.Background(), envelope.Data.SessionID)
	if err != nil || receipt.State != durable.StateFailed || receipt.Generation != 1 {
		t.Fatalf("spawn failure receipt=%+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: envelope.Data.SessionID, Limit: 10})
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "session.failed" {
		t.Fatalf("spawn failure evidence=%+v err=%v", page, err)
	}
}

func TestV1ListSessionsReturnsDurableActiveAndTerminalHistory(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	for index, state := range []durable.SessionState{durable.StateCreated, durable.StateCompleted} {
		id := fmt.Sprintf("listed-%d", index)
		created, err := store.CreateSession(ctx, durable.CreateSessionParams{
			SessionID: id, IdempotencyKey: "job-" + id, RequestHash: "sha256:" + id,
			RequestManifest: json.RawMessage(`{"agent":"claude","runtime":"docker"}`),
			Agent:           "claude", Runtime: "docker", CreatedAt: time.Unix(int64(100+index), 0).UTC(),
		})
		if err != nil {
			t.Fatalf("create listed session: %v", err)
		}
		if state == durable.StateCompleted {
			if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{
				SessionID: created.Session.ID, From: durable.StateCreated, To: durable.StateStarting, At: time.Unix(102, 0).UTC(),
			}); err != nil {
				t.Fatalf("start listed session: %v", err)
			}
			if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{
				SessionID: created.Session.ID, Runtime: "docker", ContainerID: "container-listed", CreatedAt: time.Unix(103, 0).UTC(),
			}); err != nil {
				t.Fatalf("create listed generation: %v", err)
			}
			if _, err := store.TransitionGeneration(ctx, durable.TransitionGenerationParams{
				SessionID: created.Session.ID, Generation: 1, From: durable.GenerationStarting, To: durable.GenerationRunning, At: time.Unix(104, 0).UTC(),
			}); err != nil {
				t.Fatalf("run listed generation: %v", err)
			}
			if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{
				SessionID: created.Session.ID, From: durable.StateStarting, To: durable.StateRunning, At: time.Unix(104, 0).UTC(),
			}); err != nil {
				t.Fatalf("run listed session: %v", err)
			}
			exitCode := 0
			if _, err := store.FinalizeSession(ctx, durable.FinalizeSessionParams{
				From: durable.StateRunning, GenerationFrom: durable.GenerationRunning, GenerationTo: durable.GenerationExited,
				Receipt: durable.TerminalReceipt{SessionID: created.Session.ID, Generation: 1, State: durable.StateCompleted,
					ExitCode: &exitCode, StartedAt: time.Unix(103, 0).UTC(), EndedAt: time.Unix(105, 0).UTC(), OutputHash: "sha256:listed"},
			}); err != nil {
				t.Fatalf("finalize listed session: %v", err)
			}
		}
	}
	server := NewServer(session.NewManager(), runtime.NewLocalRuntime(), agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	response := get(t, httpServer, "/api/v1/sessions")
	defer response.Body.Close()
	var envelope struct {
		Data []v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &envelope)
	if response.StatusCode != http.StatusOK || len(envelope.Data) != 2 {
		t.Fatalf("list status=%d data=%+v", response.StatusCode, envelope.Data)
	}
	states := map[durable.SessionState]bool{}
	for _, listed := range envelope.Data {
		states[listed.State] = true
		if listed.CreatedAt.IsZero() || listed.UpdatedAt.IsZero() || listed.EventsURL == "" || listed.EventStreamURL == "" {
			t.Fatalf("incomplete listed session: %+v", listed)
		}
	}
	if !states[durable.StateCreated] || !states[durable.StateCompleted] {
		t.Fatalf("listed states = %v", states)
	}
}

func TestSpawnSessionUsesDurableNativePipelineForChat(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	internalAgent := &resumeClaudeAgent{configs: make(chan agent.AgentConfig, 1)}
	registry.Register(internalAgent)
	manager := session.NewManager()
	server := NewServer(manager, runtime.NewLocalRuntime(), registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	sess, err := server.SpawnSession(context.Background(), SessionRequest{
		Agent: "claude", Runtime: "local", Prompt: "chat follow-up", Interactive: true,
		Model: "claude-opus-5", Effort: "max", Fast: true,
		Claude: &ClaudeConfig{MaxTurns: 1, AllowedTools: []string{"WebSearch"}},
		Tags:   map[string]string{"chat_name": "durable-chat"},
	})
	if err != nil {
		t.Fatalf("spawn chat session: %v", err)
	}
	select {
	case config := <-internalAgent.configs:
		if config.Model != "claude-opus-5" || config.Effort != "max" || !config.Fast ||
			config.MaxTokens != 1 || !slices.Equal(config.AllowedTools, []string{"WebSearch"}) {
			t.Fatalf("internal spawn resolved config = %+v", config)
		}
	case <-time.After(time.Second):
		t.Fatal("internal spawn did not resolve the provider command")
	}
	stored, err := store.GetSession(context.Background(), sess.ID)
	if err != nil || stored.IdempotencyKey == "" || stored.State != durable.StateRunning || stored.ActiveGeneration != 1 {
		t.Fatalf("durable chat session = %+v err=%v", stored, err)
	}
	waitForDurableTerminal(t, store, sess.ID)
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: sess.ID, Limit: 100})
	if err != nil || len(page.Events) < 2 || page.Events[len(page.Events)-1].Stream != durable.StreamTerminal {
		t.Fatalf("durable chat event ledger = %+v err=%v", page, err)
	}
}

func TestV1DockerNativeSpawnKeepsProviderArguments(t *testing.T) {
	command := []string{"claude", "-p", "hello", "--output-format", "stream-json"}
	got := runtimeSpawnCommand(command, "docker", "claude")
	if len(got) != len(command) {
		t.Fatalf("durable native Docker command = %v, want %v", got, command)
	}
	legacy := runtimeSpawnCommand(command, "docker", "claude")
	if len(legacy) != len(command) {
		t.Fatalf("direct legacy Docker command = %v, want %v", legacy, command)
	}
}

func TestV1CreateSessionRejectsChangedRequestAndScrubsGrantedSecrets(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	body := map[string]any{
		"idempotency_key": "job-v1-secret",
		"secret_grants":   []string{"PROVIDER_API_TOKEN"},
		"agent":           "sleep-test", "runtime": "test", "prompt": "original",
		"env":         map[string]string{"NORMAL_SETTING": "visible", "PROVIDER_API_TOKEN": "must-not-persist"},
		"mcp_servers": []map[string]any{{"name": "private-mcp", "type": "http", "url": "https://mcp.invalid", "token": "nested-must-not-persist"}},
	}
	first := postV1Session(t, ts.URL, body)
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		contents, _ := io.ReadAll(first.Body)
		t.Fatalf("first status=%d body=%s", first.StatusCode, contents)
	}
	stored, err := store.GetSessionByIdempotencyKey(context.Background(), "job-v1-secret")
	if err != nil {
		t.Fatalf("get durable session: %v", err)
	}
	if bytes.Contains(stored.RequestManifest, []byte("must-not-persist")) || !bytes.Contains(stored.RequestManifest, []byte("visible")) {
		t.Fatalf("stored manifest leaked or lost values: %s", stored.RequestManifest)
	}
	if len(stored.SecretGrants) != 2 || stored.SecretGrants[0] != "PROVIDER_API_TOKEN" || stored.SecretGrants[1] != "request:mcp_servers[0].token" {
		t.Fatalf("stored secret grants = %v", stored.SecretGrants)
	}

	changed := cloneJSONMap(t, body)
	changed["prompt"] = "different paid request"
	conflict := postV1Session(t, ts.URL, changed)
	defer conflict.Body.Close()
	var failure struct {
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, conflict.Body, &failure)
	if conflict.StatusCode != http.StatusConflict || failure.Error.Code != durable.CodeIdempotencyConflict || counter.Load() != 1 {
		t.Fatalf("changed request: status=%d error=%+v spawn=%d", conflict.StatusCode, failure.Error, counter.Load())
	}
}

func TestV1CreateSessionRejectsUndeclaredSecretEnvironment(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	resp := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "job-v1-undeclared-secret",
		"agent":           "sleep-test", "runtime": "test", "prompt": "must reject",
		"env": map[string]string{"ANTHROPIC_API_KEY": "must-not-persist"},
	})
	defer resp.Body.Close()
	var failure struct {
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, resp.Body, &failure)
	if resp.StatusCode != http.StatusBadRequest || failure.Error.Code != durable.CodeInvalidArgument || counter.Load() != 0 {
		t.Fatalf("undeclared secret: status=%d error=%+v spawn=%d", resp.StatusCode, failure.Error, counter.Load())
	}
	if _, err := store.GetSessionByIdempotencyKey(context.Background(), "job-v1-undeclared-secret"); !durable.IsCode(err, durable.CodeNotFound) {
		t.Fatalf("undeclared secret created durable session: %v", err)
	}
}

func TestV1CreateSessionRejectsUndeclaredOrMalformedCodexAuthGrant(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	base := map[string]any{
		"idempotency_key": "job-explicit-codex-auth", "agent": "codex", "runtime": "test", "prompt": "reject",
		"env": map[string]string{CodexAuthJSONEnv: `{"tokens":{"access_token":"secret"}}`},
	}
	undeclared := postV1Session(t, ts.URL, base)
	defer undeclared.Body.Close()
	if undeclared.StatusCode != http.StatusBadRequest || counter.Load() != 0 {
		t.Fatalf("undeclared Codex auth status=%d spawn=%d", undeclared.StatusCode, counter.Load())
	}
	malformed := cloneJSONMap(t, base)
	malformed["idempotency_key"] = "job-malformed-codex-auth"
	malformed["secret_grants"] = []string{CodexAuthJSONEnv}
	malformed["env"] = map[string]string{CodexAuthJSONEnv: `{not-json`}
	response := postV1Session(t, ts.URL, malformed)
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest || counter.Load() != 0 {
		t.Fatalf("malformed Codex auth status=%d spawn=%d", response.StatusCode, counter.Load())
	}
}

func TestClassifyRuntimeFailurePreservesStableEgressCodeAndNamesHost(t *testing.T) {
	err := classifyRuntimeFailure(&runtime.EgressError{
		Code: runtime.EgressPreflightFailed, Host: "chatgpt.com", Err: context.DeadlineExceeded,
	})
	if !durable.IsCode(err, durable.CodeEgressPreflightFailed) || !strings.Contains(err.Error(), "chatgpt.com") {
		t.Fatalf("classified runtime failure = %v", err)
	}
}

func TestClassifyNativeBootstrapDeadlineIsTyped(t *testing.T) {
	err := classifyNativeBootstrapFailure(nil, runtime.SpawnConfig{}, context.DeadlineExceeded)
	if !durable.IsCode(err, durable.CodeProviderStartupFailed) || strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("classified bootstrap failure = %v", err)
	}
}

func TestClassifyNativeBootstrapDiagnosticReadFailureDoesNotMaskProviderCause(t *testing.T) {
	rt := &egressInspectTestRuntime{inspectErr: context.DeadlineExceeded}
	err := classifyNativeBootstrapFailure(rt, runtime.SpawnConfig{Request: &SessionRequest{
		ExecutionPolicy: &ExecutionPolicy{EgressDiagnostics: true},
	}}, io.EOF)
	if !durable.IsCode(err, durable.CodeProviderStartupFailed) || strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("classified bootstrap failure = %v", err)
	}
}

type egressInspectTestRuntime struct {
	runtime.Runtime
	inspectErr error
}

func (rt *egressInspectTestRuntime) InspectEgressFailure(context.Context, runtime.SpawnConfig) error {
	return rt.inspectErr
}

func TestDurableManifestRetainsOnlyExplicitCodexAuthGrantName(t *testing.T) {
	request := SessionRequest{
		Agent: "codex", Prompt: "public research",
		ExecutionPolicy: &ExecutionPolicy{
			Version: ExecutionPolicyVersion, Workspace: "ephemeral", WorkspaceRetention: "terminal_receipt",
			Filesystem: "read_only", Network: "public_https", AllowedTools: []string{"web_search"},
			MCPServers: []string{}, HostMounts: []string{}, ApprovalPolicy: "never",
		},
		Env:          map[string]string{CodexAuthJSONEnv: `{"tokens":{"access_token":"must-not-persist"}}`},
		SecretGrants: []string{CodexAuthJSONEnv},
	}
	manifest, grants, _, err := durableRequestManifest(request, "docker")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(manifest, []byte("must-not-persist")) || bytes.Contains(manifest, []byte(CodexAuthJSONEnv)) {
		t.Fatalf("durable manifest leaked explicit credential: %s", manifest)
	}
	if len(grants) != 1 || grants[0] != CodexAuthJSONEnv {
		t.Fatalf("durable grant names = %v", grants)
	}
}

func TestV1ClaudeOutputUsesDurableNativeLedger(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	resp := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "job-v1-native-claude",
		"agent":           "claude", "runtime": "test", "prompt": "fixture",
	})
	defer resp.Body.Close()
	var created struct {
		Data  v1SessionData    `json:"data"`
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, resp.Body, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("native create status=%d data=%+v error=%+v", resp.StatusCode, created.Data, created.Error)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)

	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 10})
	if err != nil {
		t.Fatalf("list native events: %v", err)
	}
	if len(page.Events) != 4 || page.Events[0].Type != "lifecycle.provider.initialized" || page.Events[1].Type != "content.delta" || page.Events[2].Type != "turn.completed" || page.Events[3].Stream != durable.StreamTerminal {
		t.Fatalf("native event ledger = %+v", page.Events)
	}
	if string(page.Events[0].Raw) != `{"type":"system","subtype":"init","session_id":"claude-fixture-session"}` {
		t.Fatalf("first native raw = %q", page.Events[0].Raw)
	}
	generation, err := store.GetGeneration(context.Background(), created.Data.SessionID, 1)
	if err != nil || generation.ProviderID != "claude-fixture-session" || generation.ImageDigest != "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || generation.SandboxProfile != "test-native-v1" {
		t.Fatalf("native provider identity = %+v err=%v", generation, err)
	}
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.LastSequence != 4 {
		t.Fatalf("native terminal receipt = %+v err=%v", receipt, err)
	}
}

func TestV1StructuredOutputIsValidatedCommittedAndReceiptLinked(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ts := newV1SessionTestServer(t, store, &atomic.Int32{})
	response := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "job-v1-structured-claude",
		"agent":           "claude", "runtime": "test", "prompt": "fixture",
		"structured_output": map[string]any{
			"json_schema": map[string]any{
				"type": "object", "required": []string{"url"},
				"properties":           map[string]any{"url": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
			"max_bytes": 128,
		},
	})
	defer response.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	if response.StatusCode != http.StatusCreated || created.Data.OutputSchemaHash == "" {
		t.Fatalf("structured create status=%d data=%+v", response.StatusCode, created.Data)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)

	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateCompleted || receipt.ArtifactHash == "" {
		t.Fatalf("structured receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 5 || page.Events[3].Type != "output.final" || page.Events[4].Type != "session.completed" || page.Events[3].RawSHA256 != receipt.ArtifactHash {
		t.Fatalf("structured event ledger=%+v receipt=%+v", page.Events, receipt)
	}
	if got := string(page.Events[3].Raw); got != `{"url":"https://example.com"}` {
		t.Fatalf("exact final output = %q", got)
	}

	result := get(t, ts.Server, "/api/v1/sessions/"+created.Data.SessionID+"/result")
	defer result.Body.Close()
	bytes, err := io.ReadAll(result.Body)
	if err != nil || string(bytes) != `{"url":"https://example.com"}` || result.Header.Get("X-Content-SHA256") != receipt.ArtifactHash {
		t.Fatalf("result bytes=%q hash=%q err=%v", bytes, result.Header.Get("X-Content-SHA256"), err)
	}
}

func TestV1StructuredOutputFailureIsTypedAndHasNoArtifact(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ts := newV1SessionTestServer(t, store, &atomic.Int32{})
	response := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "job-v1-invalid-structured-claude",
		"agent":           "claude", "runtime": "test", "prompt": "fixture",
		"structured_output": map[string]any{
			"json_schema": map[string]any{"type": "object", "required": []string{"count"}, "properties": map[string]any{"count": map[string]any{"type": "integer"}}},
			"max_bytes":   128,
		},
	})
	defer response.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	waitForDurableTerminal(t, store, created.Data.SessionID)
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateFailed || receipt.Reason != string(durable.StateFailed) || receipt.ArtifactHash != "" {
		t.Fatalf("invalid structured receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 10})
	if err != nil || len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != "session.structured_output_invalid" {
		t.Fatalf("invalid structured terminal event = %+v err=%v", page.Events, err)
	}
}

func TestV1RuntimeResourceBreachEmitsTypedTerminalWithoutChangingReceiptContract(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&nativeClaudeFixtureAgent{})
	rt := &terminalResultRuntime{result: runtime.ExitResult{
		Code: 137, Signal: "SIGKILL", OOMKilled: true, FailureReason: "resource_limit_exceeded",
	}}
	server := NewServer(session.NewManager(), rt, registry, ServerConfig{
		DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	t.Cleanup(server.sessions.ShutdownAll)
	httpServer := httptest.NewServer(server.router)
	t.Cleanup(httpServer.Close)

	response := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-v1-resource-breach", "agent": "claude", "runtime": "test", "prompt": "fixture",
	})
	defer response.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	waitForDurableTerminal(t, store, created.Data.SessionID)
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateFailed || receipt.Reason != string(durable.StateFailed) || receipt.ExitCode == nil || *receipt.ExitCode != 137 {
		t.Fatalf("resource breach receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 20})
	if err != nil || len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != "session.resource_limit_exceeded" {
		t.Fatalf("resource breach events = %+v err=%v", page.Events, err)
	}
}

func TestV1CodexAppServerBootstrapsAndPersistsNativeLedger(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	counter := &atomic.Int32{}
	ts := newV1SessionTestServer(t, store, counter)
	resp := postV1Session(t, ts.URL, map[string]any{
		"idempotency_key": "job-v1-native-codex",
		"agent":           "codex", "runtime": "test", "prompt": "fixture prompt",
	})
	defer resp.Body.Close()
	var created struct {
		Data  v1SessionData    `json:"data"`
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, resp.Body, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("native create status=%d data=%+v error=%+v", resp.StatusCode, created.Data, created.Error)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 20})
	if err != nil {
		t.Fatalf("list Codex native events: %v", err)
	}
	if len(page.Events) != 8 || page.Events[2].Type != "lifecycle.provider.session" || page.Events[5].Type != "content.delta" || page.Events[6].Type != "turn.completed" || page.Events[7].Stream != durable.StreamTerminal {
		t.Fatalf("Codex native event ledger = %+v", page.Events)
	}
	generation, err := store.GetGeneration(context.Background(), created.Data.SessionID, 1)
	if err != nil || generation.ProviderID != "codex-fixture-thread" {
		t.Fatalf("Codex provider identity = %+v err=%v", generation, err)
	}
	inspect, err := http.Get(ts.URL + "/api/v1/sessions/" + created.Data.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer inspect.Body.Close()
	var public struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, inspect.Body, &public)
	if public.Data.ProviderSessionID != "codex-fixture-thread" || !public.Data.Resumable {
		t.Fatalf("public provider continuation metadata = %+v", public.Data)
	}
}

func TestV1CodexFollowUpUsesDurableProviderIdentity(t *testing.T) {
	store := durablememory.New()
	ctx := context.Background()
	root, err := store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: "root-codex-session", IdempotencyKey: "root-codex-job", RequestHash: "sha256:root",
		RequestManifest: json.RawMessage(`{"agent":"codex","runtime":"test"}`),
		Agent:           "codex", Runtime: "test", CreatedAt: time.Now().UTC(),
	})
	if err != nil || !root.Created {
		t.Fatalf("create root session: %+v err=%v", root, err)
	}
	if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{
		SessionID: root.Session.ID, Runtime: "test", ContainerID: "root-container",
		ProviderID: "provider-original-thread", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	counter := &atomic.Int32{}
	rt := &countingRuntime{Runtime: runtime.NewLocalRuntime(), count: counter}
	registry := agent.NewRegistry()
	registry.Register(&resumingCodexFixtureAgent{})
	server := NewServer(session.NewManager(), rt, registry, ServerConfig{
		DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()

	response := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "followup-codex-job", "agent": "codex", "runtime": "test",
		"prompt": "continue", "resume_session": root.Session.ID,
	})
	defer response.Body.Close()
	var created struct {
		Data  v1SessionData    `json:"data"`
		Error apiErrorEnvelope `json:"error"`
	}
	decodeJSON(t, response.Body, &created)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("follow-up status=%d error=%+v", response.StatusCode, created.Error)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
	generation, err := store.GetGeneration(ctx, created.Data.SessionID, 1)
	if err != nil || generation.ProviderID != "provider-original-thread" {
		t.Fatalf("follow-up provider identity = %+v err=%v", generation, err)
	}
}

func TestV1NativeCreateReturnsBeforeRuntimeSpawnCompletes(t *testing.T) {
	store := durablememory.New()
	rt := &blockingSpawnTestRuntime{
		Runtime: runtime.NewLocalRuntime(), started: make(chan struct{}), release: make(chan struct{}),
	}
	registry := agent.NewRegistry()
	registry.Register(&nativeCodexFixtureAgent{})
	server := NewServer(session.NewManager(), rt, registry, ServerConfig{
		DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	defer rt.releaseSpawn()

	payload, err := json.Marshal(map[string]any{
		"idempotency_key": "async-native-create", "agent": "codex", "runtime": "test", "prompt": "start",
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 250 * time.Millisecond}
	startedAt := time.Now()
	response, err := client.Post(httpServer.URL+"/api/v1/sessions", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("create blocked on runtime spawn: %v", err)
	}
	defer response.Body.Close()
	if elapsed := time.Since(startedAt); elapsed > 200*time.Millisecond {
		t.Fatalf("create response waited %s for runtime spawn", elapsed)
	}
	var admitted struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &admitted)
	if response.StatusCode != http.StatusCreated || admitted.Data.SessionID == "" || admitted.Data.State != durable.StateCreated {
		t.Fatalf("async admission status=%d data=%+v", response.StatusCode, admitted.Data)
	}
	select {
	case <-rt.started:
	case <-time.After(time.Second):
		t.Fatal("background runtime spawn did not start")
	}
	streamURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/api/v1/ws/sessions/" + admitted.Data.SessionID + "/events"
	connection, _, err := websocket.DefaultDialer.Dial(streamURL, nil)
	if err != nil {
		t.Fatalf("open startup stream: %v", err)
	}
	defer connection.Close()
	_ = connection.SetReadDeadline(time.Now().Add(time.Second))
	var ready map[string]any
	if err := connection.ReadJSON(&ready); err != nil || ready["frame_type"] != "stream.ready" {
		t.Fatalf("startup stream ready frame=%+v err=%v", ready, err)
	}
	var progress map[string]any
	if err := connection.ReadJSON(&progress); err != nil {
		t.Fatalf("read startup progress: %v", err)
	}
	if progress["frame_type"] != "session.progress" || progress["stage"] != "runtime.spawn" {
		t.Fatalf("startup progress frame = %+v", progress)
	}
	rt.releaseSpawn()
	waitForDurableTerminal(t, store, admitted.Data.SessionID)
}

func TestV1NativeInputAndInterruptUseActiveProviderTransport(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&interactiveCodexFixtureAgent{})
	manager := session.NewManager()
	server := NewServer(manager, runtime.NewLocalRuntime(), registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	createdResponse := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-native-controls", "agent": "codex", "runtime": "local",
		"prompt": "first", "interactive": true,
	})
	defer createdResponse.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, createdResponse.Body, &created)
	if createdResponse.StatusCode != http.StatusCreated {
		t.Fatalf("create interactive native status=%d", createdResponse.StatusCode)
	}
	waitForEventType(t, store, created.Data.SessionID, "turn.completed", 1)

	inputBody := map[string]any{"idempotency_key": "second-turn", "kind": "prompt", "text": "second"}
	inputResponse := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", inputBody)
	defer inputResponse.Body.Close()
	if inputResponse.StatusCode != http.StatusAccepted {
		t.Fatalf("native input status=%d", inputResponse.StatusCode)
	}
	repeatInput := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", inputBody)
	defer repeatInput.Body.Close()
	if repeatInput.StatusCode != http.StatusOK {
		t.Fatalf("idempotent native input status=%d", repeatInput.StatusCode)
	}
	waitForEventType(t, store, created.Data.SessionID, "content.delta", 1)
	interruptResponse := postV1Control(t, httpServer.URL, created.Data.SessionID, "interrupt", map[string]any{"idempotency_key": "interrupt-turn"})
	defer interruptResponse.Body.Close()
	if interruptResponse.StatusCode != http.StatusAccepted {
		t.Fatalf("native interrupt status=%d", interruptResponse.StatusCode)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
}

func TestV1MaintainedDockerSessionAcceptsWarmPromptAndExpiresIdle(t *testing.T) {
	store := durablememory.New()
	registry := agent.NewRegistry()
	registry.Register(&interactiveCodexFixtureAgent{})
	manager := session.NewManager()
	rt := &portableImportTestRuntime{
		Runtime:     runtime.NewLocalRuntime(),
		exportState: testProviderStateTar(t, "rollout/thread.jsonl", []byte("warm portable state")),
	}
	server := NewServer(manager, rt, registry, ServerConfig{
		DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	createdResponse := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-maintained-warm", "agent": "codex", "runtime": "docker", "prompt": "first",
		"container_lease": map[string]any{"mode": "maintain", "idle_ttl": "150ms", "portable_resume": true},
	})
	defer createdResponse.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, createdResponse.Body, &created)
	if createdResponse.StatusCode != http.StatusCreated {
		t.Fatalf("create maintained session status=%d", createdResponse.StatusCode)
	}
	waitForEventType(t, store, created.Data.SessionID, "turn.completed", 1)
	stored, err := store.GetSession(context.Background(), created.Data.SessionID)
	if err != nil || stored.State != durable.StateRunning {
		t.Fatalf("maintained session after first turn=%+v err=%v", stored, err)
	}

	body := map[string]any{"idempotency_key": "maintained-second", "kind": "prompt", "text": "second"}
	response := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", body)
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("warm prompt status=%d", response.StatusCode)
	}
	repeat := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", body)
	repeat.Body.Close()
	if repeat.StatusCode != http.StatusOK {
		t.Fatalf("idempotent warm prompt status=%d", repeat.StatusCode)
	}
	waitForEventType(t, store, created.Data.SessionID, "turn.completed", 2)
	waitForDurableTerminal(t, store, created.Data.SessionID)
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateCompleted || receipt.Reason != "completed" {
		t.Fatalf("idle-expiry receipt=%+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 100})
	if err != nil || len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != "session.completed" {
		t.Fatalf("idle-expiry event disagrees with receipt: %+v err=%v", page.Events, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, manifest, latestErr := server.resumeStates.Latest(created.Data.SessionID)
		if latestErr == nil {
			if manifest.ProviderSessionID != "codex-controls-thread" {
				t.Fatalf("automatic portable state=%+v", manifest)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("automatic portable state was not created: %v", latestErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Expiration is a latency boundary, not the end of the logical session.
	wake := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", map[string]any{"idempotency_key": "after-idle-expiry", "kind": "prompt", "text": "third"})
	wake.Body.Close()
	if wake.StatusCode != http.StatusAccepted {
		t.Fatalf("expired lease wake status=%d", wake.StatusCode)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
	continued, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || continued.Generation != 2 || continued.State != durable.StateCompleted {
		t.Fatalf("expired lease receipt=%+v err=%v", continued, err)
	}
	// A retry of an earlier warm prompt must not start a third generation.
	warmRetry := postV1Control(t, httpServer.URL, created.Data.SessionID, "input", body)
	warmRetry.Body.Close()
	if warmRetry.StatusCode != http.StatusOK {
		t.Fatalf("old warm prompt retry status=%d", warmRetry.StatusCode)
	}
}

func TestV1CancelCommitsCancelledTerminalReceiptIdempotently(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&cancelCodexFixtureAgent{})
	manager := session.NewManager()
	server := NewServer(manager, runtime.NewLocalRuntime(), registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	createdResponse := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-native-cancel", "agent": "codex", "runtime": "local",
		"prompt": "start", "interactive": true,
	})
	defer createdResponse.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, createdResponse.Body, &created)
	waitForEventType(t, store, created.Data.SessionID, "turn.completed", 1)
	waitForEventType(t, store, created.Data.SessionID, "tool.call", 1)
	cancelBody := map[string]any{"idempotency_key": "cancel-once"}
	cancelResponse := postV1Control(t, httpServer.URL, created.Data.SessionID, "cancel", cancelBody)
	defer cancelResponse.Body.Close()
	if cancelResponse.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status=%d", cancelResponse.StatusCode)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateCancelled {
		t.Fatalf("cancel receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 100})
	if err != nil || len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != "session.cancelled" {
		t.Fatalf("cancel terminal ledger = %+v err=%v", page, err)
	}
	for _, event := range page.Events {
		if event.Type == "tool.result" {
			t.Fatalf("cancelled in-flight tool unexpectedly completed: %+v", page.Events)
		}
	}
	repeat := postV1Control(t, httpServer.URL, created.Data.SessionID, "cancel", cancelBody)
	defer repeat.Body.Close()
	if repeat.StatusCode != http.StatusOK {
		t.Fatalf("idempotent cancel status=%d", repeat.StatusCode)
	}
}

func TestV1CancelClosesGenerationlessStartingAdmissionIdempotently(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	created, err := store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: "generationless-cancel", IdempotencyKey: "generationless-cancel-job", RequestHash: "sha256:generationless-cancel",
		RequestManifest: []byte(`{"agent":"codex","runtime":"docker"}`), Agent: "codex", Runtime: "docker", CreatedAt: time.Unix(2_100, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{
		SessionID: created.Session.ID, From: durable.StateCreated, To: durable.StateStarting, At: time.Unix(2_101, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(session.NewManager(), &recoveryTestRuntime{}, agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	body := map[string]any{"idempotency_key": "close-generationless"}
	response := postV1Control(t, httpServer.URL, created.Session.ID, "cancel", body)
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("generationless cancel status=%d", response.StatusCode)
	}
	repeat := postV1Control(t, httpServer.URL, created.Session.ID, "cancel", body)
	defer repeat.Body.Close()
	if repeat.StatusCode != http.StatusOK {
		t.Fatalf("generationless repeat cancel status=%d", repeat.StatusCode)
	}
	terminate := postV1Control(t, httpServer.URL, created.Session.ID, "terminate", map[string]any{"idempotency_key": "terminate-generationless"})
	defer terminate.Body.Close()
	if terminate.StatusCode != http.StatusConflict {
		t.Fatalf("generationless terminate after cancel status=%d, want 409", terminate.StatusCode)
	}
	stored, err := store.GetSession(ctx, created.Session.ID)
	if err != nil || stored.State != durable.StateCancelled || stored.ActiveGeneration != 1 {
		t.Fatalf("generationless cancelled session=%+v err=%v", stored, err)
	}
	receipt, err := store.GetTerminalReceipt(ctx, created.Session.ID)
	if err != nil || receipt.State != durable.StateCancelled || receipt.Reason != "cancelled" {
		t.Fatalf("generationless cancelled receipt=%+v err=%v", receipt, err)
	}
}

func TestV1TerminateIsDistinctFromCallerCancellation(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&cancelCodexFixtureAgent{})
	server := NewServer(session.NewManager(), runtime.NewLocalRuntime(), registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	createdResponse := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-native-terminate", "agent": "codex", "runtime": "local",
		"prompt": "start", "interactive": true,
	})
	defer createdResponse.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, createdResponse.Body, &created)
	waitForEventType(t, store, created.Data.SessionID, "turn.completed", 1)
	terminated := postV1Control(t, httpServer.URL, created.Data.SessionID, "terminate", map[string]any{"idempotency_key": "terminate-once"})
	defer terminated.Body.Close()
	if terminated.StatusCode != http.StatusAccepted {
		t.Fatalf("terminate status=%d", terminated.StatusCode)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)
	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateCancelled || receipt.Reason != "terminated" {
		t.Fatalf("terminate receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 100})
	if err != nil || page.Events[len(page.Events)-1].Type != "session.terminated" {
		t.Fatalf("terminate ledger = %+v err=%v", page, err)
	}
}

func TestV1NativeSessionTimeoutCommitsDurableTerminalProof(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(&cancelCodexFixtureAgent{})
	server := NewServer(session.NewManager(), runtime.NewLocalRuntime(), registry, ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()

	createdResponse := postV1Session(t, httpServer.URL, map[string]any{
		"idempotency_key": "job-native-timeout", "agent": "codex", "runtime": "local",
		"prompt": "start", "interactive": true, "timeout": "250ms",
	})
	defer createdResponse.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, createdResponse.Body, &created)
	if createdResponse.StatusCode != http.StatusCreated {
		t.Fatalf("create timeout session status=%d", createdResponse.StatusCode)
	}
	waitForDurableTerminal(t, store, created.Data.SessionID)

	receipt, err := store.GetTerminalReceipt(context.Background(), created.Data.SessionID)
	if err != nil || receipt.State != durable.StateTimedOut {
		t.Fatalf("timeout receipt = %+v err=%v", receipt, err)
	}
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: created.Data.SessionID, Limit: 100})
	if err != nil {
		t.Fatalf("list timeout events: %v", err)
	}
	types := make([]string, 0, len(page.Events))
	for _, event := range page.Events {
		types = append(types, event.Type)
	}
	// Retained provider records may drain between timeout intent, dispatch and
	// receipt. Preserve that evidence; only the timeout proof's causal order
	// and the final terminal event are required, not adjacency in the ledger.
	wantProof := []string{"control.timeout.requested", "control.timeout.dispatched", "session.timed_out"}
	var proof []string
	for _, eventType := range types {
		if slices.Contains(wantProof, eventType) {
			proof = append(proof, eventType)
		}
	}
	if !slices.Equal(proof, wantProof) || len(types) == 0 || types[len(types)-1] != "session.timed_out" {
		t.Fatalf("timeout event proof = %v (ledger %v), want %v and terminal last", proof, types, wantProof)
	}
}

func TestActiveNativeSessionDoesNotReclassifyClaimedTerminalAsCancelled(t *testing.T) {
	active := newActiveNativeSession(nil)
	if reason := active.terminalReason(); reason != "" {
		t.Fatalf("natural terminal reason = %q, want empty", reason)
	}
	if active.beginCancel() {
		t.Fatal("cancel claimed a process whose natural terminal path already won")
	}
}

func TestRuntimeTerminalStateDistinguishesFailureSignalAndOOM(t *testing.T) {
	for _, test := range []struct {
		name   string
		result runtime.ExitResult
		want   durable.SessionState
	}{
		{name: "success", result: runtime.ExitResult{Code: 0}, want: durable.StateCompleted},
		{name: "failure", result: runtime.ExitResult{Code: 7}, want: durable.StateFailed},
		{name: "unproven signal shaped exit", result: runtime.ExitResult{Code: 143}, want: durable.StateIndeterminate},
		{name: "signal", result: runtime.ExitResult{Code: 143, Signal: "SIGTERM"}, want: durable.StateCrashed},
		{name: "oom", result: runtime.ExitResult{Code: 137, Signal: "SIGKILL", OOMKilled: true}, want: durable.StateCrashed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := runtimeTerminalState(test.result); got != test.want {
				t.Fatalf("terminal state = %s, want %s", got, test.want)
			}
		})
	}
}

func TestFinalizeV1SessionDoesNotGuessUnprovenSignal(t *testing.T) {
	store, sessionID := runningRecoveryStore(t)
	server := NewServer(session.NewManager(), &recoveryTestRuntime{}, agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	server.finalizeV1Session(sessionID, runtime.ExitResult{Code: 143})
	receipt, err := store.GetTerminalReceipt(context.Background(), sessionID)
	if err != nil || receipt.State != durable.StateIndeterminate || receipt.Signal != "" {
		t.Fatalf("ambiguous signal receipt = %+v err=%v", receipt, err)
	}
	generation, err := store.GetGeneration(context.Background(), sessionID, 1)
	if err != nil || generation.State != durable.GenerationIndeterminate {
		t.Fatalf("ambiguous signal generation = %+v err=%v", generation, err)
	}
}

func TestFinalizeV1SessionPersistsOOMReceiptProof(t *testing.T) {
	store, sessionID := runningRecoveryStore(t)
	server := NewServer(session.NewManager(), &recoveryTestRuntime{}, agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	startedAt := time.Unix(2_001, 0).UTC()
	endedAt := time.Unix(2_010, 0).UTC()
	server.finalizeV1Session(sessionID, runtime.ExitResult{
		Code: 137, Signal: "SIGKILL", OOMKilled: true, StartedAt: startedAt, EndedAt: endedAt,
	})
	receipt, err := store.GetTerminalReceipt(context.Background(), sessionID)
	if err != nil || receipt.State != durable.StateCrashed || receipt.Signal != "SIGKILL" || receipt.ExitCode == nil || *receipt.ExitCode != 137 {
		t.Fatalf("OOM receipt = %+v err=%v", receipt, err)
	}
	if !receipt.StartedAt.Equal(startedAt) || !receipt.EndedAt.Equal(endedAt) {
		t.Fatalf("OOM receipt timestamps = %s .. %s", receipt.StartedAt, receipt.EndedAt)
	}
}

func TestFinalizeV1SessionReleasesEphemeralWorkspaceAfterReceipt(t *testing.T) {
	store, err := durablesqlite.Open(filepath.Join(t.TempDir(), "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	request := SessionRequest{Agent: "codex", Runtime: "docker", Prompt: "research", ExecutionPolicy: &ExecutionPolicy{
		Workspace: "ephemeral", Filesystem: "read_only", Network: "public_https",
		AllowedTools: []string{"web_search"}, ApprovalPolicy: "never",
	}}
	manifest, grants, requestHash, err := durableRequestManifest(request, "docker")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	createdAt := time.Now().Add(-time.Second).UTC()
	created, err := store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: "11111111-2222-4333-8444-555555555555", IdempotencyKey: "release-policy-job",
		RequestHash: requestHash, RequestManifest: manifest, SecretGrants: grants,
		Agent: "codex", Runtime: "docker", CreatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{SessionID: created.Session.ID, From: durable.StateCreated, To: durable.StateStarting, At: createdAt.Add(time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{SessionID: created.Session.ID, Runtime: "docker", ContainerID: "release-container", CreatedAt: createdAt.Add(2 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionGeneration(ctx, durable.TransitionGenerationParams{SessionID: created.Session.ID, Generation: 1, From: durable.GenerationStarting, To: durable.GenerationRunning, At: createdAt.Add(3 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{SessionID: created.Session.ID, From: durable.StateStarting, To: durable.StateRunning, At: createdAt.Add(4 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	rt := &releasingTestRuntime{released: make(chan string, 1)}
	server := NewServer(session.NewManager(), rt, agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store),
	})
	server.finalizeV1Session(created.Session.ID, runtime.ExitResult{Code: 0})
	if _, err := store.GetTerminalReceipt(ctx, created.Session.ID); err != nil {
		t.Fatalf("terminal receipt missing before release: %v", err)
	}
	select {
	case released := <-rt.released:
		if released != created.Session.ID {
			t.Fatalf("released session = %q", released)
		}
	default:
		t.Fatal("ephemeral session was not released after terminal receipt")
	}
	server.RestoreRecoveredSessions(nil, "docker")
	select {
	case released := <-rt.released:
		if released != created.Session.ID {
			t.Fatalf("restart-released session = %q", released)
		}
	default:
		t.Fatal("startup reconciliation did not retry terminal retention")
	}
}

func TestActiveNativeSessionWaitsForDurableCancelOutcome(t *testing.T) {
	active := newActiveNativeSession(nil)
	if !active.beginCancel() {
		t.Fatal("cancel did not claim active process")
	}
	reason := make(chan string, 1)
	go func() { reason <- active.terminalReason() }()
	select {
	case got := <-reason:
		t.Fatalf("terminal reason returned before cancel settled: %q", got)
	case <-time.After(10 * time.Millisecond):
	}
	active.settleCancel(durable.StateCancelled)
	select {
	case got := <-reason:
		if got != "cancelled" {
			t.Fatalf("settled terminal reason = %q, want cancelled", got)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal reason did not unblock after cancel settled")
	}
}

func TestActiveNativeSessionTimeoutWinsTerminalBoundary(t *testing.T) {
	active := newActiveNativeSession(nil)
	if !active.beginTimeout() {
		t.Fatal("timeout did not claim active process")
	}
	if active.beginCancel() {
		t.Fatal("cancel claimed process after timeout won")
	}
	reason := make(chan string, 1)
	go func() { reason <- active.terminalReason() }()
	select {
	case got := <-reason:
		t.Fatalf("terminal reason returned before timeout settled: %q", got)
	case <-time.After(10 * time.Millisecond):
	}
	active.settleTimeout(durable.StateTimedOut)
	select {
	case got := <-reason:
		if got != "timed_out" {
			t.Fatalf("settled terminal reason = %q, want timed_out", got)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal reason did not unblock after timeout settled")
	}
}

func postV1Control(t *testing.T, baseURL, sessionID, operation string, body any) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal control: %v", err)
	}
	response, err := http.Post(baseURL+"/api/v1/sessions/"+sessionID+"/"+operation, "application/json", bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("post control: %v", err)
	}
	return response
}

func waitForEventType(t *testing.T, store durable.Store, sessionID, eventType string, minimum int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: sessionID, Limit: 100})
		if err == nil {
			count := 0
			for _, event := range page.Events {
				if event.Type == eventType {
					count++
				}
			}
			if count >= minimum {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s did not persist %d %s events", sessionID, minimum, eventType)
}

type v1SessionTestServer struct {
	*httptest.Server
	manager *session.Manager
}

func newV1SessionTestServer(t *testing.T, store durable.Store, counter *atomic.Int32) *v1SessionTestServer {
	t.Helper()
	rt := &countingRuntime{Runtime: runtime.NewLocalRuntime(), count: counter}
	reg := agent.NewRegistry()
	reg.Register(&sleepAgent{})
	reg.Register(&nativeClaudeFixtureAgent{})
	reg.Register(&nativeCodexFixtureAgent{})
	mgr := session.NewManager()
	server := NewServer(mgr, rt, reg, ServerConfig{
		DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	t.Cleanup(mgr.ShutdownAll)
	ts := httptest.NewServer(server.router)
	t.Cleanup(ts.Close)
	return &v1SessionTestServer{Server: ts, manager: mgr}
}

type nativeClaudeFixtureAgent struct{}

func (*nativeClaudeFixtureAgent) Name() string { return "claude" }

func (*nativeClaudeFixtureAgent) BuildCmd(_ string, config agent.AgentConfig) ([]string, error) {
	result := "done"
	delta := "hello"
	if len(config.JSONSchema) > 0 {
		result = `{"url":"https://example.com"}`
		delta = result
	}
	deltaJSON, _ := json.Marshal(delta)
	resultJSON, _ := json.Marshal(result)
	return []string{"/bin/sh", "-c", `IFS= read -r prompt
printf '%s\n' '{"type":"system","subtype":"init","session_id":"claude-fixture-session"}' "$1" "$2"`, "--",
		`{"type":"stream_event","event":{"delta":{"type":"text_delta","text":` + string(deltaJSON) + `}}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":` + string(resultJSON) + `}`}, nil
}

func (*nativeClaudeFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }

type nativeCodexFixtureAgent struct{}

func (*nativeCodexFixtureAgent) Name() string { return "codex" }

func (*nativeCodexFixtureAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `
IFS= read -r initialize
printf '%s\n' '{"id":0,"result":{"userAgent":"codex-fixture"}}'
IFS= read -r initialized
IFS= read -r thread_start
printf '%s\n' '{"id":1,"result":{"threadId":"codex-fixture-thread"}}'
printf '%s\n' '{"method":"thread/started","params":{"threadId":"codex-fixture-thread"}}'
IFS= read -r turn_start
printf '%s\n' '{"id":2,"result":{}}'
printf '%s\n' '{"method":"turn/started","params":{"threadId":"codex-fixture-thread","turnId":"codex-fixture-turn"}}'
printf '%s\n' '{"method":"item/agentMessage/delta","params":{"threadId":"codex-fixture-thread","turnId":"codex-fixture-turn","delta":"hello"}}'
printf '%s\n' '{"method":"turn/completed","params":{"threadId":"codex-fixture-thread","turnId":"codex-fixture-turn","status":"completed","usage":{"inputTokens":2,"outputTokens":1}}}'
`}, nil
}

func (*nativeCodexFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }

type resumingCodexFixtureAgent struct{}

func (*resumingCodexFixtureAgent) Name() string { return "codex" }
func (*resumingCodexFixtureAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `
IFS= read -r initialize
printf '%s\n' '{"id":0,"result":{"userAgent":"codex-resume-fixture"}}'
IFS= read -r initialized
IFS= read -r thread_resume
case "$thread_resume" in
  *'"method":"thread/resume"'*'"threadId":"provider-original-thread"'*) ;;
  *) printf 'expected durable thread/resume, got %s\n' "$thread_resume" >&2; exit 9 ;;
esac
printf '%s\n' '{"id":1,"result":{"threadId":"provider-original-thread"}}'
IFS= read -r turn_start
printf '%s\n' '{"id":2,"result":{}}' '{"method":"turn/started","params":{"threadId":"provider-original-thread","turnId":"resumed-turn"}}' '{"method":"item/agentMessage/delta","params":{"threadId":"provider-original-thread","turnId":"resumed-turn","delta":"continued"}}' '{"method":"turn/completed","params":{"threadId":"provider-original-thread","turnId":"resumed-turn","status":"completed"}}'
`}, nil
}
func (*resumingCodexFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }

type interactiveCodexFixtureAgent struct{}

func (*interactiveCodexFixtureAgent) Name() string { return "codex" }
func (*interactiveCodexFixtureAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `
IFS= read -r initialize
printf '%s\n' '{"id":0,"result":{"userAgent":"codex-controls"}}'
IFS= read -r initialized
IFS= read -r thread_start
printf '%s\n' '{"id":1,"result":{"threadId":"codex-controls-thread"}}' '{"method":"thread/started","params":{"threadId":"codex-controls-thread"}}'
IFS= read -r first_turn
printf '%s\n' '{"id":2,"result":{}}' '{"method":"turn/started","params":{"threadId":"codex-controls-thread","turnId":"turn-1"}}' '{"method":"turn/completed","params":{"threadId":"codex-controls-thread","turnId":"turn-1","status":"completed"}}'
IFS= read -r second_turn
printf '%s\n' '{"id":3,"result":{}}' '{"method":"turn/started","params":{"threadId":"codex-controls-thread","turnId":"turn-2"}}' '{"method":"item/agentMessage/delta","params":{"threadId":"codex-controls-thread","turnId":"turn-2","delta":"second answer"}}' '{"method":"turn/completed","params":{"threadId":"codex-controls-thread","turnId":"turn-2","status":"completed"}}'
IFS= read -r interrupt
printf '%s\n' '{"id":4,"result":{}}'
`}, nil
}
func (*interactiveCodexFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) {
	return nil, false
}

type cancelCodexFixtureAgent struct{}

func (*cancelCodexFixtureAgent) Name() string { return "codex" }
func (*cancelCodexFixtureAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `
IFS= read -r initialize
printf '%s\n' '{"id":0,"result":{"userAgent":"codex-cancel"}}'
IFS= read -r initialized
IFS= read -r thread_start
printf '%s\n' '{"id":1,"result":{"threadId":"codex-cancel-thread"}}' '{"method":"thread/started","params":{"threadId":"codex-cancel-thread"}}'
IFS= read -r first_turn
printf '%s\n' '{"id":2,"result":{}}' '{"method":"turn/started","params":{"threadId":"codex-cancel-thread","turnId":"turn-cancel"}}' '{"method":"turn/completed","params":{"threadId":"codex-cancel-thread","turnId":"turn-cancel","status":"completed"}}'
printf '%s\n' '{"method":"turn/started","params":{"threadId":"codex-cancel-thread","turnId":"turn-tool"}}' '{"method":"item/started","params":{"threadId":"codex-cancel-thread","turnId":"turn-tool","item":{"id":"tool-cancel","type":"command_execution","command":"sleep 60"}}}'
IFS= read -r wait_for_cancel
`}, nil
}
func (*cancelCodexFixtureAgent) ParseOutput([]byte) (*agent.AgentResult, bool) {
	return nil, false
}

type countingRuntime struct {
	Runtime runtime.Runtime
	count   *atomic.Int32
}

type blockingSpawnTestRuntime struct {
	runtime.Runtime
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
}

func (*blockingSpawnTestRuntime) Name() string { return "test" }
func (rt *blockingSpawnTestRuntime) Spawn(ctx context.Context, config runtime.SpawnConfig) (runtime.ProcessHandle, error) {
	rt.startedOnce.Do(func() { close(rt.started) })
	select {
	case <-rt.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return rt.Runtime.Spawn(ctx, config)
}
func (rt *blockingSpawnTestRuntime) releaseSpawn() {
	rt.releaseOnce.Do(func() { close(rt.release) })
}

type terminalResultRuntime struct {
	result runtime.ExitResult
}

func (*terminalResultRuntime) Name() string { return "test" }
func (rt *terminalResultRuntime) Spawn(ctx context.Context, config runtime.SpawnConfig) (runtime.ProcessHandle, error) {
	handle, err := runtime.NewLocalRuntime().Spawn(ctx, config)
	if err != nil {
		return nil, err
	}
	wait := make(chan runtime.ExitResult, 1)
	go func() {
		observed := <-handle.Wait()
		result := rt.result
		result.StartedAt = observed.StartedAt
		result.EndedAt = observed.EndedAt
		wait <- result
		close(wait)
	}()
	return &imageIdentifiedTestHandle{ProcessHandle: &terminalResultHandle{ProcessHandle: handle, wait: wait}}, nil
}
func (*terminalResultRuntime) Recover(context.Context) ([]runtime.ProcessHandle, error) {
	return nil, nil
}
func (*terminalResultRuntime) Cleanup(context.Context) error { return nil }

type terminalResultHandle struct {
	runtime.ProcessHandle
	wait <-chan runtime.ExitResult
}

func (handle *terminalResultHandle) Wait() <-chan runtime.ExitResult { return handle.wait }

type admissionTestRuntime struct {
	admissionErr        error
	requestAdmissionErr error
	spawnErr            error
}

func (*admissionTestRuntime) Name() string { return "test" }
func (rt *admissionTestRuntime) CheckAdmission(context.Context) error {
	return rt.admissionErr
}
func (rt *admissionTestRuntime) CheckRequestAdmission(context.Context, runtime.SpawnConfig) error {
	return rt.requestAdmissionErr
}
func (rt *admissionTestRuntime) Spawn(context.Context, runtime.SpawnConfig) (runtime.ProcessHandle, error) {
	return nil, rt.spawnErr
}
func (*admissionTestRuntime) Recover(context.Context) ([]runtime.ProcessHandle, error) {
	return nil, nil
}
func (*admissionTestRuntime) Cleanup(context.Context) error { return nil }

type releasingTestRuntime struct {
	recoveryTestRuntime
	released chan string
}

func (runtime *releasingTestRuntime) ReleaseSession(_ context.Context, sessionID string) error {
	runtime.released <- sessionID
	return nil
}

func (counting *countingRuntime) Name() string { return "test" }

func (counting *countingRuntime) Spawn(ctx context.Context, config runtime.SpawnConfig) (runtime.ProcessHandle, error) {
	counting.count.Add(1)
	handle, err := counting.Runtime.Spawn(ctx, config)
	if err != nil {
		return nil, err
	}
	return &imageIdentifiedTestHandle{ProcessHandle: handle}, nil
}

type imageIdentifiedTestHandle struct{ runtime.ProcessHandle }

func (*imageIdentifiedTestHandle) RuntimeImageDigest() string {
	return "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}
func (*imageIdentifiedTestHandle) NativeStdio() bool { return true }

func (counting *countingRuntime) Recover(ctx context.Context) ([]runtime.ProcessHandle, error) {
	return counting.Runtime.Recover(ctx)
}

func (counting *countingRuntime) Cleanup(ctx context.Context) error {
	return counting.Runtime.Cleanup(ctx)
}

func postV1Session(t *testing.T, baseURL string, body any) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal v1 request: %v", err)
	}
	resp, err := http.Post(baseURL+"/api/v1/sessions", "application/json", bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("post v1 session: %v", err)
	}
	return resp
}

func cloneJSONMap(t *testing.T, value map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal clone: %v", err)
	}
	var cloned map[string]any
	if err := json.Unmarshal(raw, &cloned); err != nil {
		t.Fatalf("unmarshal clone: %v", err)
	}
	return cloned
}

func waitForDurableTerminal(t *testing.T, store durable.Store, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		stored, err := store.GetSession(context.Background(), sessionID)
		if err == nil && stored.State.Terminal() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s did not become durably terminal", sessionID)
}

func TestV1SessionViewRetainsTaskOwnership(t *testing.T) {
	counter := &atomic.Int32{}
	store := durablememory.New()
	ts := newV1SessionTestServer(t, store, counter)
	defer ts.Close()
	response := postV1Session(t, ts.URL, map[string]any{"idempotency_key": "task-owned", "task_id": "persist-task", "agent": "sleep-test", "runtime": "test", "prompt": "hello"})
	defer response.Body.Close()
	var data struct {
		Data map[string]any `json:"data"`
	}
	decodeJSON(t, response.Body, &data)
	if data.Data["task_id"] != "persist-task" {
		t.Fatalf("missing ownership: %v", data.Data["task_id"])
	}
}

func TestV1SessionViewReturnsTags(t *testing.T) {
	counter := &atomic.Int32{}
	store := durablememory.New()
	ts := newV1SessionTestServer(t, store, counter)
	defer ts.Close()
	response := postV1Session(t, ts.URL, map[string]any{"idempotency_key": "tagged", "agent": "sleep-test", "runtime": "test", "prompt": "hello", "tags": map[string]string{"managed_by": "persist"}})
	defer response.Body.Close()
	var created struct {
		Data map[string]any `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	tags, _ := created.Data["tags"].(map[string]any)
	if tags["managed_by"] != "persist" {
		t.Fatalf("create view tags = %v", created.Data["tags"])
	}
	get, err := http.Get(ts.URL + "/api/v1/sessions/" + created.Data["session_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer get.Body.Close()
	var fetched struct {
		Data map[string]any `json:"data"`
	}
	decodeJSON(t, get.Body, &fetched)
	tags, _ = fetched.Data["tags"].(map[string]any)
	if tags["managed_by"] != "persist" {
		t.Fatalf("get view tags = %v", fetched.Data["tags"])
	}
}
