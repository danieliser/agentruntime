package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
)

// questionAgent is a Claude wire fixture that asks one AskUserQuestion and
// reports what AgentD answered. No provider CLI or model is involved.
type questionAgent struct{ script string }

func (a *questionAgent) Name() string                                  { return "claude" }
func (a *questionAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }
func (a *questionAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	return []string{"/bin/sh", "-c", `IFS= read -r prompt
printf '%s\n' '{"type":"system","subtype":"init","session_id":"fixture-thread"}' '{"type":"control_request","request_id":"ask1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","tool_use_id":"tu1","input":{"questions":[{"question":"Which database?","header":"DB","options":[{"label":"Postgres","description":"relational"},{"label":"SQLite","description":"file"}],"multiSelect":false}]}}}'
` + a.script}, nil
}

// answeredThenWait reports "answer_ok" only when the answer reaches the
// provider in Claude's AskUserQuestion shape, then waits for stdin to close.
const answeredThenWait = `IFS= read -r answer
case "$answer" in *'"behavior":"allow"'*'"answers":{"Which database?":"Postgres"}'*) ;; *) exit 9 ;; esac
printf '%s\n' '{"type":"system","subtype":"answer_ok"}'
IFS= read -r never`

// eventually polls cond until it holds. The ceiling only guards a hang: each
// condition here is reached as soon as the fixture runs.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	if d, ok := t.Deadline(); ok && time.Until(d) < time.Minute {
		deadline = d.Add(-5 * time.Second)
	}
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func storedEventTypes(t *testing.T, store durable.Store, sessionID string) []string {
	t.Helper()
	page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: sessionID, Limit: 1000})
	if err != nil {
		return nil
	}
	types := make([]string, 0, len(page.Events))
	for _, event := range page.Events {
		types = append(types, event.Type)
	}
	return types
}

func waitForType(t *testing.T, store durable.Store, sessionID, eventType string) {
	t.Helper()
	eventually(t, eventType, func() bool {
		for _, got := range storedEventTypes(t, store, sessionID) {
			if got == eventType {
				return true
			}
		}
		return false
	})
}

func waitTerminal(t *testing.T, store durable.Store, sessionID string) {
	t.Helper()
	eventually(t, "terminal session", func() bool {
		stored, err := store.GetSession(context.Background(), sessionID)
		return err == nil && stored.State.Terminal()
	})
}

// requestTimeline returns the approval and question events in stream order.
func requestTimeline(t *testing.T, events []eventEnvelope) ([]string, map[string]eventEnvelope) {
	t.Helper()
	var order []string
	byType := map[string]eventEnvelope{}
	for i, event := range events {
		if event.Sequence != int64(i+1) {
			t.Fatalf("event %d has sequence %d", i, event.Sequence)
		}
		if event.Type == "control.approval.request" || strings.HasPrefix(event.Type, "approval.") || strings.HasPrefix(event.Type, "question.") {
			order = append(order, event.Type)
			byType[event.Type] = event
		}
	}
	return order, byType
}

func getJSON(t *testing.T, url string) (int, string) {
	t.Helper()
	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func postRoute(t *testing.T, base, id, route string, body map[string]any) (int, string) {
	t.Helper()
	response := postV1Control(t, base, id, route, body)
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(raw)
}

func TestQuestionAnsweredThroughQuestionsRoute(t *testing.T) {
	base, store := newApprovalTestServerWith(t, &questionAgent{script: answeredThenWait}, ServerConfig{})
	id, status, body := createApprovalSession(t, base, map[string]any{"timeout": "1h", "question_timeout": "45m"})
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	waitForType(t, store, id, "question.requested")

	_, approvals := getJSON(t, base+"/api/v1/sessions/"+id+"/approvals")
	if !strings.Contains(approvals, `"kind":"question"`) || !strings.Contains(approvals, `"timeout":"45m0s"`) {
		t.Fatalf("approvals list %s", approvals)
	}
	_, listed := getJSON(t, base+"/api/v1/sessions/"+id+"/questions")
	var page struct {
		Data struct {
			Questions []v1PendingQuestion `json:"questions"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(listed), &page); err != nil || len(page.Data.Questions) != 1 {
		t.Fatalf("questions %s", listed)
	}
	q := page.Data.Questions[0]
	if string(q.RequestID) != `"ask1"` || len(q.Questions) != 1 || q.Questions[0].ID != "1" || q.Questions[0].Question != "Which database?" || len(q.Questions[0].Options) != 2 {
		t.Fatalf("question %+v", q)
	}

	for _, bad := range []map[string]any{
		{"request_id": "ask1", "idempotency_key": "k", "answers": map[string]any{"9": []string{"x"}}},
		{"request_id": "ask1", "idempotency_key": "k", "answers": map[string]any{"1": []string{"Postgres"}}, "decision": "decline"},
		{"request_id": "ask1", "idempotency_key": "k"},
	} {
		if code, text := postRoute(t, base, id, "questions", bad); code != http.StatusBadRequest {
			t.Fatalf("bad answer %v: %d %s", bad, code, text)
		}
	}
	answer := map[string]any{"request_id": "ask1", "idempotency_key": "human-1", "answers": map[string]any{"1": []string{"Postgres"}}, "actor": "dana"}
	if code, text := postRoute(t, base, id, "questions", answer); code != http.StatusAccepted {
		t.Fatalf("answer %d %s", code, text)
	}
	eventually(t, "the fixture to accept the answer", func() bool {
		page, err := store.ListEvents(context.Background(), durable.EventQuery{SessionID: id, Limit: 1000})
		for _, event := range page.Events {
			if err == nil && strings.Contains(string(event.Raw), "answer_ok") {
				return true
			}
		}
		return false
	})
	if code, text := postRoute(t, base, id, "questions", answer); code != http.StatusOK || !strings.Contains(text, `"idempotent":true`) {
		t.Fatalf("retry %d %s", code, text)
	}
	changed := map[string]any{"request_id": "ask1", "idempotency_key": "human-2", "answers": map[string]any{"1": []string{"SQLite"}}}
	if code, text := postRoute(t, base, id, "questions", changed); code != http.StatusConflict {
		t.Fatalf("changed answer %d %s", code, text)
	}
	cancel := postV1Control(t, base, id, "cancel", map[string]any{"idempotency_key": "stop"})
	cancel.Body.Close()
	waitTerminal(t, store, id)

	order, events := requestTimeline(t, replayEvents(t, base, id))
	if strings.Join(order, ",") != "control.approval.request,approval.requested,question.requested,approval.resolved,question.answered" {
		t.Fatalf("order %v", order)
	}
	var requested questionEvent
	_ = json.Unmarshal(events["question.requested"].Payload, &requested)
	if requested.Timeout != "45m0s" || len(requested.Questions) != 1 || requested.Questions[0].Options[0].Label != "Postgres" {
		t.Fatalf("question.requested %s", events["question.requested"].Payload)
	}
	var answered questionEvent
	_ = json.Unmarshal(events["question.answered"].Payload, &answered)
	if answered.Decision != "answer" || answered.DecidedBy != "client" || answered.Actor != "dana" || answered.Answers["1"][0] != "Postgres" {
		t.Fatalf("question.answered %s", events["question.answered"].Payload)
	}
	if resolved := decodePayload(t, events["approval.resolved"]); resolved.Decision != "accept" || resolved.Kind != "question" {
		t.Fatalf("approval.resolved %s", events["approval.resolved"].Payload)
	}
	// The control record identifies the answers by a keyed digest only:
	// nothing stored can be checked offline against a guessed answer.
	encoded, _ := json.Marshal(map[string][]string{"1": {"Postgres"}})
	plain := sha256.Sum256(encoded)
	keyed := 0
	for _, event := range replayEvents(t, base, id) {
		text := string(event.Payload)
		if strings.Contains(text, hex.EncodeToString(plain[:])) || strings.Contains(text, "answers_sha256") {
			t.Fatalf("%s stores an unkeyed answer digest: %s", event.Type, text)
		}
		if strings.HasPrefix(event.Type, "control.question") && strings.Contains(text, `"answers_hmac":"hmac-sha256:`) {
			keyed++
		}
	}
	if keyed == 0 {
		t.Fatal("no control record carries the keyed answer digest")
	}
}

func TestQuestionExpiryRefusesLateAnswer(t *testing.T) {
	// The approval timeout stays long: questions have their own clock.
	base, store := newApprovalTestServerWith(t, &questionAgent{script: answerThenWait}, ServerConfig{ApprovalTimeout: time.Hour})
	id, status, body := createApprovalSession(t, base, map[string]any{"timeout": "2h", "question_timeout": "1s"})
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	waitForType(t, store, id, "question.expired")
	code, text := postRoute(t, base, id, "questions", map[string]any{"request_id": "ask1", "idempotency_key": "late", "answers": map[string]any{"1": []string{"Postgres"}}})
	if code != http.StatusConflict || !strings.Contains(text, `"question_expired"`) || !strings.Contains(text, "the provider received a decline") {
		t.Fatalf("late answer %d %s", code, text)
	}
	code, text = postRoute(t, base, id, "approvals", map[string]any{"request_id": "ask1", "idempotency_key": "late2", "decision": "accept"})
	if code != http.StatusConflict || !strings.Contains(text, `"approval_expired"`) {
		t.Fatalf("late decision %d %s", code, text)
	}
	order, events := requestTimeline(t, replayEvents(t, base, id))
	if strings.Join(order, ",") != "control.approval.request,approval.requested,question.requested,approval.expired,question.expired" {
		t.Fatalf("order %v", order)
	}
	var expired questionEvent
	_ = json.Unmarshal(events["question.expired"].Payload, &expired)
	if expired.Decision != "decline" || expired.DecidedBy != "agentd" || expired.Reason != "timeout" || expired.Timeout != "1s" || expired.ProviderNotified == nil || !*expired.ProviderNotified {
		t.Fatalf("question.expired %s", events["question.expired"].Payload)
	}
	cancel := postV1Control(t, base, id, "cancel", map[string]any{"idempotency_key": "stop"})
	cancel.Body.Close()
	waitTerminal(t, store, id)
}

func TestQuestionTimeoutResolution(t *testing.T) {
	for _, test := range []struct {
		request          SessionRequest
		daemon, approval time.Duration
		want             time.Duration
	}{
		{SessionRequest{}, 0, 5 * time.Minute, 5 * time.Minute},
		{SessionRequest{ApprovalTimeout: "2m", Timeout: "1h"}, 0, 2 * time.Minute, 2 * time.Minute},
		{SessionRequest{}, 3 * time.Hour, 5 * time.Minute, 3 * time.Hour},
		{SessionRequest{QuestionTimeout: "40m", Timeout: "1h"}, 3 * time.Hour, 5 * time.Minute, 40 * time.Minute},
	} {
		got, err := resolveQuestionTimeout(test.request, test.daemon, test.approval)
		if err != nil || got != test.want {
			t.Fatalf("%+v: got %s err %v", test, got, err)
		}
	}
	base, _ := newApprovalTestServer(t, answerThenFinish, ServerConfig{})
	for _, test := range []struct {
		extra map[string]any
		want  string
	}{
		{map[string]any{"question_timeout": "25h", "timeout": "48h"}, "between 1s and 24h0m0s"},
		{map[string]any{"question_timeout": "later"}, "must be a duration"},
		{map[string]any{"question_timeout": "10m"}, "question_timeout 10m0s exceeds the session timeout 5m0s"},
	} {
		_, status, body := createApprovalSession(t, base, test.extra)
		if status != http.StatusBadRequest || !strings.Contains(body, test.want) {
			t.Fatalf("%v: %d %s", test.extra, status, body)
		}
	}
}

func TestQuestionCapabilities(t *testing.T) {
	for _, test := range []struct {
		config   ServerConfig
		want     string
		inherits string
	}{
		{ServerConfig{}, "5m0s", "approval_timeout"},
		{ServerConfig{ApprovalTimeout: 10 * time.Minute, QuestionTimeout: 2 * time.Hour}, "2h0m0s", ""},
	} {
		base, _ := newApprovalTestServer(t, answerThenFinish, test.config)
		_, body := getJSON(t, base+"/api/v1/capabilities")
		var capabilities struct {
			Data v1Capabilities `json:"data"`
		}
		_ = json.Unmarshal([]byte(body), &capabilities)
		got := capabilities.Data.Questions
		if got.DefaultTimeout != test.want || got.InheritsFrom != test.inherits || got.RequestField != "question_timeout" || got.ExpiredCode != "question_expired" ||
			len(got.Events) != 4 || got.Providers["claude"] != "AskUserQuestion" || got.Providers["codex"] != "item/tool/requestUserInput" || !capabilities.Data.Approvals.Questions {
			t.Fatalf("questions capabilities %+v", got)
		}
	}
}
