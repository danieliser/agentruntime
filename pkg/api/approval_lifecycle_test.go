package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/session"
	"github.com/gorilla/websocket"
)

// approvalAgent is a Claude wire fixture: it asks for one tool approval and
// reports what AgentD answered. No provider CLI or model is involved.
type approvalAgent struct{ script string }

func (a *approvalAgent) Name() string                                  { return "claude" }
func (a *approvalAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }
func (a *approvalAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `IFS= read -r prompt
printf '%s\n' '{"type":"system","subtype":"init","session_id":"fixture-thread"}' '{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tu1","input":{"command":"echo hi","description":"greet"}}}'
` + a.script}, nil
}

const (
	// answerThenFinish reports the decision as the turn result.
	answerThenFinish = `IFS= read -r answer
case "$answer" in *'"behavior":"deny"'*) result=declined ;; *'"behavior":"allow"'*) result=allowed ;; *) exit 9 ;; esac
printf '{"type":"result","subtype":"success","is_error":false,"result":"%s"}\n' "$result"`
	// answerThenWait stays alive after the answer until stdin closes.
	answerThenWait = `IFS= read -r answer
case "$answer" in *'"behavior":"deny"'*) ;; *) exit 9 ;; esac
IFS= read -r never`
)

func newApprovalTestServer(t *testing.T, script string, config ServerConfig) (string, durable.Store) {
	t.Helper()
	return newApprovalTestServerWith(t, &approvalAgent{script: script}, config)
}

func newApprovalTestServerWith(t *testing.T, fixture agent.Agent, config ServerConfig) (string, durable.Store) {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := agent.NewRegistry()
	registry.Register(fixture)
	config.DataDir, config.LogDir = t.TempDir(), filepath.Join(t.TempDir(), "logs")
	config.DurableStore, config.EventBroker = store, eventstream.New(store)
	server := NewServer(session.NewManager(), &continuationRuntime{name: "local"}, registry, config)
	httpServer := httptest.NewServer(server.router)
	t.Cleanup(httpServer.Close)
	return httpServer.URL, store
}

func createApprovalSession(t *testing.T, baseURL string, extra map[string]any) (string, int, string) {
	t.Helper()
	request := map[string]any{"idempotency_key": "approval-" + t.Name(), "agent": "claude", "runtime": "local", "prompt": "go"}
	for key, value := range extra {
		request[key] = value
	}
	response := postV1Session(t, baseURL, request)
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	var created struct {
		Data v1SessionData `json:"data"`
	}
	_ = json.Unmarshal(body, &created)
	return created.Data.SessionID, response.StatusCode, string(body)
}

func replayEvents(t *testing.T, baseURL, sessionID string) []eventEnvelope {
	t.Helper()
	response, err := http.Get(baseURL + "/api/v1/sessions/" + sessionID + "/events?after_sequence=0&limit=1000")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var page struct {
		Data eventPageEnvelope `json:"data"`
	}
	decodeJSON(t, response.Body, &page)
	return page.Data.Events
}

// approvalTimeline checks contiguous sequences and returns the approval
// events, keyed by type, in stream order.
func approvalTimeline(t *testing.T, events []eventEnvelope) ([]string, map[string]eventEnvelope) {
	t.Helper()
	var order []string
	byType := map[string]eventEnvelope{}
	for i, event := range events {
		if event.Sequence != int64(i+1) {
			t.Fatalf("event %d has sequence %d", i, event.Sequence)
		}
		if event.Type == "control.approval.request" || strings.HasPrefix(event.Type, "approval.") {
			order = append(order, event.Type)
			byType[event.Type] = event
		}
	}
	return order, byType
}

func decodePayload(t *testing.T, event eventEnvelope) approvalEvent {
	t.Helper()
	var payload approvalEvent
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("%s payload: %v", event.Type, err)
	}
	return payload
}

func TestApprovalResolvedEventCarriesDecisionAndActor(t *testing.T) {
	base, store := newApprovalTestServer(t, answerThenFinish, ServerConfig{})
	id, status, body := createApprovalSession(t, base, nil)
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	waitForEventType(t, store, id, "approval.requested", 1)

	response, err := http.Get(base + "/api/v1/sessions/" + id + "/approvals")
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(listed), `"timeout":"5m0s"`) {
		t.Fatalf("default approval timeout changed: %s", listed)
	}

	decision := postV1Control(t, base, id, "approvals", map[string]any{"request_id": "r1", "decision": "decline", "idempotency_key": "human-1", "actor": "dana@example.test"})
	decision.Body.Close()
	if decision.StatusCode != http.StatusAccepted {
		t.Fatalf("decision status %d", decision.StatusCode)
	}
	waitForDurableTerminal(t, store, id)

	order, events := approvalTimeline(t, replayEvents(t, base, id))
	if strings.Join(order, ",") != "control.approval.request,approval.requested,approval.resolved" {
		t.Fatalf("approval order %v", order)
	}
	requested := decodePayload(t, events["approval.requested"])
	if string(requested.RequestID) != `"r1"` || requested.Method != "can_use_tool" || requested.Timeout != "5m0s" || requested.CanAccept == nil || !*requested.CanAccept ||
		requested.ExpiresAt == nil || requested.ExpiresAt.Sub(*requested.RequestedAt) != 5*time.Minute || requested.Summary == nil || requested.Summary.Command != "echo hi" {
		t.Fatalf("requested payload %s", events["approval.requested"].Payload)
	}
	resolved := decodePayload(t, events["approval.resolved"])
	if resolved.Decision != "decline" || resolved.DecidedBy != "client" || resolved.Actor != "dana@example.test" || events["approval.resolved"].Stream != durable.StreamControl {
		t.Fatalf("resolved payload %s", events["approval.resolved"].Payload)
	}
}

func TestApprovalExpiryIsDurableAndRefusesLateDecision(t *testing.T) {
	base, store := newApprovalTestServer(t, answerThenWait, ServerConfig{ApprovalTimeout: time.Hour})
	id, status, body := createApprovalSession(t, base, map[string]any{"approval_timeout": "1s", "timeout": "1m"})
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	// The WebSocket carries the lifecycle live, after replaying what is stored.
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(base, "http")+"/api/v1/ws/sessions/"+id+"/events?after_sequence=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The order below is fixed by AgentD, not by timing: the transport holds a
	// request away from expiry until its provider record and approval.requested
	// are stored, so a slow ingest can no longer put approval.expired first.
	// The read deadline only guards a hang.
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
	var ready streamReadyFrame
	if err := conn.ReadJSON(&ready); err != nil {
		t.Fatal(err)
	}
	var live []string
	for len(live) < 2 {
		var event eventEnvelope
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("websocket after %v: %v", live, err)
		}
		if strings.HasPrefix(event.Type, "approval.") {
			live = append(live, event.Type)
		}
	}
	if strings.Join(live, ",") != "approval.requested,approval.expired" {
		t.Fatalf("websocket approval events %v", live)
	}

	late := postV1Control(t, base, id, "approvals", map[string]any{"request_id": "r1", "decision": "accept", "idempotency_key": "too-late"})
	lateBody, _ := io.ReadAll(late.Body)
	late.Body.Close()
	if late.StatusCode != http.StatusConflict || !strings.Contains(string(lateBody), `"approval_expired"`) || !strings.Contains(string(lateBody), "the provider received a decline") {
		t.Fatalf("late decision %d %s", late.StatusCode, lateBody)
	}
	list, err := http.Get(base + "/api/v1/sessions/" + id + "/approvals")
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := io.ReadAll(list.Body)
	list.Body.Close()
	if !strings.Contains(string(listed), `"approvals":[]`) {
		t.Fatalf("expired approval still listed: %s", listed)
	}

	order, events := approvalTimeline(t, replayEvents(t, base, id))
	if strings.Join(order, ",") != "control.approval.request,approval.requested,approval.expired" {
		t.Fatalf("approval order %v", order)
	}
	requested := decodePayload(t, events["approval.requested"])
	if requested.Timeout != "1s" || requested.ExpiresAt.Sub(*requested.RequestedAt) != time.Second {
		t.Fatalf("session override ignored: %s", events["approval.requested"].Payload)
	}
	expired := decodePayload(t, events["approval.expired"])
	if expired.Decision != "decline" || expired.DecidedBy != "agentd" || expired.Reason != "timeout" || expired.ProviderNotified == nil || !*expired.ProviderNotified {
		t.Fatalf("expired payload %s", events["approval.expired"].Payload)
	}

	cancel := postV1Control(t, base, id, "cancel", map[string]any{"idempotency_key": "stop"})
	cancel.Body.Close()
	waitForDurableTerminal(t, store, id)
}

func TestApprovalCancelledWhenProviderExits(t *testing.T) {
	base, store := newApprovalTestServer(t, `exit 0`, ServerConfig{})
	id, status, body := createApprovalSession(t, base, nil)
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	waitForDurableTerminal(t, store, id)
	order, events := approvalTimeline(t, replayEvents(t, base, id))
	if strings.Join(order, ",") != "control.approval.request,approval.requested,approval.cancelled" {
		t.Fatalf("approval order %v", order)
	}
	if cancelled := decodePayload(t, events["approval.cancelled"]); cancelled.Reason != "session_ended" {
		t.Fatalf("cancelled payload %s", events["approval.cancelled"].Payload)
	}
}

func TestApprovalTimeoutAdmission(t *testing.T) {
	base, _ := newApprovalTestServer(t, answerThenFinish, ServerConfig{})
	for _, test := range []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{"above maximum", map[string]any{"approval_timeout": "25h", "timeout": "48h"}, "between 1s and 24h0m0s"},
		{"below minimum", map[string]any{"approval_timeout": "500ms"}, "between 1s and 24h0m0s"},
		{"not a duration", map[string]any{"approval_timeout": "soon"}, "must be a duration"},
		{"longer than the session timeout", map[string]any{"approval_timeout": "10m"}, "exceeds the session timeout 5m0s"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, status, body := createApprovalSession(t, base, test.extra)
			if status != http.StatusBadRequest || !strings.Contains(body, test.want) || !strings.Contains(body, `"invalid_argument"`) {
				t.Fatalf("status %d body %s", status, body)
			}
		})
	}
}

func TestResolveApprovalTimeout(t *testing.T) {
	for _, test := range []struct {
		request SessionRequest
		daemon  time.Duration
		want    time.Duration
	}{
		{SessionRequest{}, 0, 5 * time.Minute},
		{SessionRequest{}, 2 * time.Hour, 2 * time.Hour},
		{SessionRequest{ApprovalTimeout: "30m", Timeout: "1h"}, 2 * time.Hour, 30 * time.Minute},
		{SessionRequest{ApprovalTimeout: "24h", Timeout: "24h"}, 0, 24 * time.Hour},
	} {
		got, err := resolveApprovalTimeout(test.request, test.daemon)
		if err != nil || got != test.want {
			t.Fatalf("%+v daemon %s: got %s err %v", test.request, test.daemon, got, err)
		}
	}
	if err := ValidateApprovalTimeout(25 * time.Hour); err == nil {
		t.Fatal("daemon default above the maximum accepted")
	}
}

func TestApprovalCapabilitiesReportDaemonDefault(t *testing.T) {
	for _, test := range []struct {
		daemon time.Duration
		want   string
	}{{0, "5m0s"}, {90 * time.Minute, "1h30m0s"}} {
		base, _ := newApprovalTestServer(t, answerThenFinish, ServerConfig{ApprovalTimeout: test.daemon})
		response, err := http.Get(base + "/api/v1/capabilities")
		if err != nil {
			t.Fatal(err)
		}
		var capabilities struct {
			Data v1Capabilities `json:"data"`
		}
		decodeJSON(t, response.Body, &capabilities)
		response.Body.Close()
		got := capabilities.Data.Approvals
		if got.DefaultTimeout != test.want || got.MaximumTimeout != "24h0m0s" || got.MinimumTimeout != "1s" || got.RequestField != "approval_timeout" ||
			got.ExpiredCode != "approval_expired" || len(got.Events) != 4 {
			t.Fatalf("daemon %s: approvals capabilities %+v", test.daemon, got)
		}
	}
}

func TestDaemonDefaultApprovalTimeoutApplies(t *testing.T) {
	base, store := newApprovalTestServer(t, answerThenFinish, ServerConfig{ApprovalTimeout: 3 * time.Minute})
	id, status, body := createApprovalSession(t, base, nil)
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	waitForEventType(t, store, id, "approval.requested", 1)
	_, events := approvalTimeline(t, replayEvents(t, base, id))
	if requested := decodePayload(t, events["approval.requested"]); requested.Timeout != "3m0s" {
		t.Fatalf("daemon default ignored: %s", events["approval.requested"].Payload)
	}
	decision := postV1Control(t, base, id, "approvals", map[string]any{"request_id": "r1", "decision": "accept", "idempotency_key": "ok"})
	decision.Body.Close()
	waitForDurableTerminal(t, store, id)
}
