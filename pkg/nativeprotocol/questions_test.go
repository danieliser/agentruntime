package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const claudeQuestion = `{"type":"control_request","request_id":"q1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","tool_use_id":"tu9","input":{"questions":[` +
	`{"question":"Which database?","header":"DB","options":[{"label":"Postgres","description":"relational"},{"label":"SQLite","description":"file"}],"multiSelect":false},` +
	`{"question":"Which extras?","header":"Extras","options":[{"label":"Cache","description":""},{"label":"Queue","description":""}],"multiSelect":true}]}}}`

const codexQuestion = `{"id":31,"method":"item/tool/requestUserInput","params":{"threadId":"t","turnId":"u","itemId":"i","isBlocking":true,"questions":[` +
	`{"id":"color","header":"Color","question":"Pick a color","isOther":false,"isSecret":false,"options":[{"label":"red","description":""},{"label":"blue","description":""}]},` +
	`{"id":"token","header":"Token","question":"Paste the token","isOther":true,"isSecret":true,"options":null}]}}`

func TestClaudeAskUserQuestionIsAQuestionWithItsOwnClock(t *testing.T) {
	tr, w := approvalTransport(t, ProviderClaude)
	tr.ConfigureRequests(RequestConfig{ApprovalTimeout: time.Minute, QuestionTimeout: 2 * time.Hour})
	created, _ := tr.observeApproval([]byte(claudeQuestion))
	if created == nil || created.Kind != RequestKindQuestion || !created.CanAccept || created.Timeout != "2h0m0s" {
		t.Fatalf("question %+v", created)
	}
	bash, _ := tr.observeApproval([]byte(`{"type":"control_request","request_id":"r2","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`))
	if bash == nil || bash.Kind != RequestKindApproval || bash.Timeout != "1m0s" {
		t.Fatalf("approval %+v", bash)
	}
	questions, err := ParseQuestions(ProviderClaude, *created)
	if err != nil || len(questions) != 2 || questions[0].ID != "1" || !questions[0].AllowOther || questions[0].MultiSelect || !questions[1].MultiSelect {
		t.Fatalf("questions %+v %v", questions, err)
	}
	if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`"r2"`), map[string][]string{"1": {"x"}}); err == nil {
		t.Fatal("answered an approval")
	}
	if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`"q1"`), map[string][]string{"1": {"Postgres", "SQLite"}}); err == nil {
		t.Fatal("two answers to a single-select question accepted")
	}
	if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`"q1"`), map[string][]string{"1": {"Postgres"}, "2": {"Cache", "Queue"}}); err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Response struct {
			RequestID string `json:"request_id"`
			Response  struct {
				Behavior     string `json:"behavior"`
				UpdatedInput struct {
					Questions []json.RawMessage `json:"questions"`
					Answers   map[string]string `json:"answers"`
				} `json:"updatedInput"`
			} `json:"response"`
		} `json:"response"`
	}
	if err := json.Unmarshal(w.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	got := sent.Response.Response
	if sent.Response.RequestID != "q1" || got.Behavior != "allow" || len(got.UpdatedInput.Questions) != 2 ||
		got.UpdatedInput.Answers["Which database?"] != "Postgres" || got.UpdatedInput.Answers["Which extras?"] != "Cache, Queue" {
		t.Fatalf("answer sent %s", w.String())
	}
	if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`"q1"`), map[string][]string{"1": {"Postgres"}}); err == nil {
		t.Fatal("question answered twice")
	}
}

func TestCodexRequestUserInputAnswersAndDeclines(t *testing.T) {
	adapter, _ := NewAdapter(ProviderCodex)
	if derived, err := adapter.Decode([]byte(codexQuestion)); err != nil || derived.Type != "control.question.request" || !strings.Contains(string(derived.Payload), `"request_id":31`) {
		t.Fatalf("derived %s %s %v", derived.Type, derived.Payload, err)
	}
	tr, w := approvalTransport(t, ProviderCodex)
	created, _ := tr.observeApproval([]byte(codexQuestion))
	if created == nil || created.Kind != RequestKindQuestion || created.CanAccept || created.Timeout != "5m0s" {
		t.Fatalf("question %+v", created)
	}
	if err := tr.DecideApproval(context.Background(), json.RawMessage(`31`), "accept"); err == nil {
		t.Fatal("accepted a Codex question without answers")
	}
	for _, bad := range []map[string][]string{
		{},
		{"nope": {"red"}},
		{"color": {"green"}},
		{"color": {""}},
	} {
		if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`31`), bad); err == nil {
			t.Fatalf("invalid answers %v accepted", bad)
		}
	}
	if w.Len() != 0 {
		t.Fatalf("refused answers reached the provider: %s", w.String())
	}
	if err := tr.AnswerQuestion(context.Background(), json.RawMessage(`31`), map[string][]string{"color": {"blue"}, "token": {"s3cret"}}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":31,"result":{"answers":{"color":{"answers":["blue"]},"token":{"answers":["s3cret"]}}}}` + "\n"; w.String() != want {
		t.Fatalf("answer sent %s", w.String())
	}

	declined, w2 := approvalTransport(t, ProviderCodex)
	declined.observeApproval([]byte(codexQuestion))
	if err := declined.DecideApproval(context.Background(), json.RawMessage(`31`), "decline"); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":31,"result":{"answers":{}}}` + "\n"; w2.String() != want {
		t.Fatalf("decline sent %s", w2.String())
	}

	expired, w3 := approvalTransport(t, ProviderCodex)
	expired.observeApproval([]byte(codexQuestion))
	expired.expireApprovals(time.Now().Add(time.Hour))
	if want := `{"id":31,"result":{"answers":{}}}` + "\n"; w3.String() != want {
		t.Fatalf("expiry sent %s", w3.String())
	}
}

func TestQuestionSummariesAreBoundedAndKeepSecretsOut(t *testing.T) {
	p := PendingApproval{Kind: RequestKindQuestion, Method: CodexQuestionMethod, Params: json.RawMessage(`{"questions":[{"id":"long","header":"h","question":"` + strings.Repeat("é", 400) + `","options":[]},{"id":"token","header":"t","question":"Paste","isSecret":true}]}`)}
	summary := SummarizeQuestions(ProviderCodex, p)
	if len(summary.Questions) != 2 || len(summary.Questions[0].Question) > maxApprovalSummaryField || !summary.Truncated || !summary.Questions[1].Secret {
		t.Fatalf("summary %+v", summary)
	}
	answers, _ := SummarizeAnswers(ProviderCodex, p, map[string][]string{"long": {"fine"}, "token": {"s3cret"}})
	raw, _ := json.Marshal(answers)
	if strings.Contains(string(raw), "s3cret") || answers["long"][0] != "fine" {
		t.Fatalf("answers summary %s", raw)
	}
}

func TestHeldRequestWaitsForItsRecord(t *testing.T) {
	tr, w := approvalTransport(t, ProviderCodex)
	tr.ConfigureRequests(RequestConfig{ApprovalTimeout: time.Minute, HoldUntilRecorded: true})
	tr.observeApproval([]byte(`{"id":5,"method":"item/commandExecution/requestApproval","params":{}}`))
	tr.expireApprovals(time.Now().Add(time.Hour))
	if len(tr.PendingApprovals()) != 0 || w.Len() != 0 {
		t.Fatalf("unrecorded request listed or expired: %s", w.String())
	}
	if err := tr.DecideApproval(context.Background(), json.RawMessage(`5`), "accept"); err == nil {
		t.Fatal("unrecorded request decided")
	}
	tr.MarkApprovalRecorded(json.RawMessage(`5`))
	if len(tr.PendingApprovals()) != 1 {
		t.Fatal("recorded request not listed")
	}
	tr.expireApprovals(time.Now().Add(time.Hour))
	if !strings.Contains(w.String(), `"decision":"decline"`) {
		t.Fatalf("recorded request not expired: %s", w.String())
	}
}

func TestRestoredRequestsKeepTheirClockAndEndedOnesStayEnded(t *testing.T) {
	tr, w := approvalTransport(t, ProviderClaude)
	requestedAt := time.Now().Add(-4 * time.Minute).UTC().Round(0)
	log := &outcomeLog{}
	tr.ConfigureRequests(RequestConfig{ApprovalTimeout: 5 * time.Minute, HoldUntilRecorded: true, Observer: log.observe, Restored: []RestoredRequest{
		{RequestID: json.RawMessage(`"open"`), Method: "can_use_tool", Kind: RequestKindApproval, RequestedAt: requestedAt, ExpiresAt: requestedAt.Add(5 * time.Minute), Timeout: "5m0s"},
		{RequestID: json.RawMessage(`"done"`), Method: "can_use_tool", Kind: RequestKindApproval, Ended: true},
		{RequestID: json.RawMessage(`"silent"`), Method: "can_use_tool", Kind: RequestKindQuestion, RequestedAt: requestedAt, ExpiresAt: requestedAt.Add(time.Minute), Timeout: "1m0s"},
	}})
	if len(tr.PendingApprovals()) != 0 {
		t.Fatal("restored requests listed before the provider repeated them")
	}
	if again, _ := tr.observeApproval([]byte(`{"type":"control_request","request_id":"done","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`)); again != nil {
		t.Fatal("an answered request reopened on replay")
	}
	if again, _ := tr.observeApproval([]byte(`{"type":"control_request","request_id":"open","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}`)); again != nil {
		t.Fatal("a restored request was announced again")
	}
	pending := tr.PendingApprovals()
	if len(pending) != 1 || string(pending[0].RequestID) != `"open"` || !pending[0].RequestedAt.Equal(requestedAt) || pending[0].Timeout != "5m0s" || !pending[0].CanAccept {
		t.Fatalf("restored request %+v", pending)
	}
	// The one the provider never repeated still expires on its own clock.
	tr.expireApprovals(time.Now())
	if !strings.Contains(w.String(), `"request_id":"silent"`) || !strings.Contains(w.String(), `"behavior":"deny"`) || strings.Contains(w.String(), `"open"`) {
		t.Fatalf("expiry wrote %s", w.String())
	}
	if got := log.all(); len(got) != 1 || string(got[0].Approval.RequestID) != `"silent"` || !got[0].Approval.IsQuestion() {
		t.Fatalf("outcomes %+v", got)
	}
}

func TestResponseRacingExpiryIsRefusedAsExpired(t *testing.T) {
	tr, _ := approvalTransport(t, ProviderCodex)
	tr.observeApproval([]byte(`{"id":8,"method":"item/commandExecution/requestApproval","params":{}}`))
	p := tr.approvals["n:8"]
	p.ExpiresAt = time.Now().Add(-time.Millisecond)
	tr.approvals["n:8"] = p
	if _, state := tr.LookupRequest(json.RawMessage(`8`)); state != RequestExpiring {
		t.Fatalf("state %v", state)
	}
	err := tr.DecideApproval(context.Background(), json.RawMessage(`8`), "accept")
	var native *Error
	if !errors.As(err, &native) || native.Code != CodeExpired {
		t.Fatalf("decision on an expiring request: %v", err)
	}
	// Claimed by the expiry worker, decline not yet reported.
	tr.mu.Lock()
	delete(tr.approvals, "n:8")
	tr.expiring = map[string]PendingApproval{"n:8": p}
	tr.mu.Unlock()
	err = tr.DecideApproval(context.Background(), json.RawMessage(`8`), "accept")
	if !errors.As(err, &native) || native.Code != CodeExpired {
		t.Fatalf("decision on a claimed request: %v", err)
	}
}
