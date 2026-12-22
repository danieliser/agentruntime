package nativeprotocol

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type outcomeLog struct {
	mu   sync.Mutex
	list []ApprovalOutcome
}

func (l *outcomeLog) observe(o ApprovalOutcome) {
	l.mu.Lock()
	l.list = append(l.list, o)
	l.mu.Unlock()
}

func (l *outcomeLog) all() []ApprovalOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]ApprovalOutcome(nil), l.list...)
}

func TestApprovalDefaultTimeoutUnchanged(t *testing.T) {
	tr, _ := approvalTransport(t, ProviderCodex)
	before := time.Now()
	created, _ := tr.observeApproval([]byte(`{"id":7,"method":"item/commandExecution/requestApproval","params":{"command":"ls"}}`))
	if created == nil {
		t.Fatal("new approval not reported")
	}
	if DefaultApprovalTimeout != 5*time.Minute {
		t.Fatalf("default changed: %s", DefaultApprovalTimeout)
	}
	if got := created.ExpiresAt.Sub(before); got < 5*time.Minute-time.Second || got > 5*time.Minute+time.Second {
		t.Fatalf("expires in %s, want 5m", got)
	}
	if created.Timeout != "5m0s" || created.RequestedAt.IsZero() {
		t.Fatalf("timeout %q requested_at %s", created.Timeout, created.RequestedAt)
	}
	if again, _ := tr.observeApproval([]byte(`{"id":7,"method":"item/commandExecution/requestApproval","params":{"command":"ls"}}`)); again != nil {
		t.Fatal("re-observed approval reported as new")
	}
}

func TestApprovalConfiguredTimeoutHonoured(t *testing.T) {
	tr, _ := approvalTransport(t, ProviderClaude)
	tr.ConfigureApprovals(2*time.Hour, nil)
	created, _ := tr.observeApproval([]byte(`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}`))
	if created == nil || created.ExpiresAt.Sub(created.RequestedAt) != 2*time.Hour || created.Timeout != "2h0m0s" {
		t.Fatalf("configured timeout ignored: %+v", created)
	}
	pending := tr.PendingApprovals()
	if len(pending) != 1 || !pending[0].ExpiresAt.Equal(created.ExpiresAt) {
		t.Fatalf("pending %+v", pending)
	}
}

func TestApprovalExpiryReportsOutcomeAfterDecline(t *testing.T) {
	tr, w := approvalTransport(t, ProviderCodex)
	log := &outcomeLog{}
	tr.ConfigureApprovals(time.Minute, log.observe)
	tr.observeApproval([]byte(`{"id":42,"method":"item/fileChange/requestApproval","params":{}}`))
	tr.expireApprovals(time.Now().Add(2 * time.Minute))
	if !strings.Contains(w.String(), `"decision":"decline"`) {
		t.Fatalf("provider did not receive a decline: %s", w.String())
	}
	got := log.all()
	if len(got) != 1 || got[0].Phase != ApprovalPhaseExpired || got[0].Reason != "timeout" || !got[0].ProviderNotified || string(got[0].Approval.RequestID) != "42" {
		t.Fatalf("outcomes %+v", got)
	}
	err := tr.DecideApproval(context.Background(), json.RawMessage(`42`), "accept")
	if err == nil {
		t.Fatal("decision after expiry accepted")
	}
}

func TestProviderWithdrawalTravelsOnItsRecord(t *testing.T) {
	for _, test := range []struct {
		provider Provider
		request  string
		withdraw string
		id       string
	}{
		{ProviderClaude, `{"type":"control_request","request_id":"r9","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`, `{"type":"control_cancel_request","request_id":"r9"}`, `"r9"`},
		{ProviderCodex, `{"id":9,"method":"item/commandExecution/requestApproval","params":{}}`, `{"method":"serverRequest/resolved","params":{"threadId":"t","requestId":9}}`, `9`},
	} {
		tr, w := approvalTransport(t, test.provider)
		tr.observeApproval([]byte(test.request))
		_, ended := tr.observeApproval([]byte(test.withdraw))
		if len(tr.PendingApprovals()) != 0 {
			t.Fatalf("%s: withdrawn approval still pending", test.provider)
		}
		if ended == nil || ended.Phase != ApprovalPhaseCancelled || ended.Reason != "provider_withdrew" || string(ended.Approval.RequestID) != test.id {
			t.Fatalf("%s: outcome %+v", test.provider, ended)
		}
		if w.Len() != 0 {
			t.Fatalf("%s: wrote to provider after withdrawal: %s", test.provider, w.String())
		}
		// A withdrawal of an unknown or already-answered request reports nothing.
		if _, again := tr.observeApproval([]byte(test.withdraw)); again != nil {
			t.Fatalf("%s: repeated withdrawal reported", test.provider)
		}
	}
}

func TestSessionEndCancelsPendingApprovals(t *testing.T) {
	process := newFakeProcess()
	adapter, err := NewAdapter(ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}
	tr := NewStreamTransport(adapter, process.IO(), RecoveryMetadata{})
	log := &outcomeLog{}
	tr.ConfigureApprovals(time.Hour, log.observe)
	if err := tr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = process.stdoutW.Write([]byte(`{"id":5,"method":"item/commandExecution/requestApproval","params":{"command":"ls"}}` + "\n"))
	}()
	select {
	case record := <-tr.Records():
		if record.Approval == nil || string(record.Approval.RequestID) != "5" {
			t.Fatalf("record does not carry its new approval: %+v", record.Approval)
		}
	case <-hangGuard(t):
		t.Fatal("no record")
	}
	_ = process.stdoutW.Close()
	_ = process.stderrW.Close()
	process.wait <- Exit{}
	select {
	case <-tr.Wait():
	case <-hangGuard(t):
		t.Fatal("transport did not exit")
	}
	if len(log.all()) != 0 {
		t.Fatal("cancelled before the owner stored the records")
	}
	tr.CancelPendingApprovals()
	tr.CancelPendingApprovals()
	got := log.all()
	if len(got) != 1 || got[0].Phase != ApprovalPhaseCancelled || got[0].Reason != "session_ended" {
		t.Fatalf("outcomes %+v", got)
	}
}

func TestApprovalSummaryIsBounded(t *testing.T) {
	long := strings.Repeat("x", 4096)
	p := PendingApproval{Method: "can_use_tool", Params: json.RawMessage(`{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tu1","input":{"command":"` + long + `","description":"list","secret_blob":"abc"}}`)}
	s := SummarizeApproval(ProviderClaude, p)
	if s.ToolName != "Bash" || s.ToolUseID != "tu1" || s.Description != "list" {
		t.Fatalf("summary %+v", s)
	}
	if len(s.Command) > maxApprovalSummaryField || !s.Truncated {
		t.Fatalf("command not bounded: %d truncated=%v", len(s.Command), s.Truncated)
	}
	if strings.Join(s.InputKeys, ",") != "command,description,secret_blob" {
		t.Fatalf("input keys %v", s.InputKeys)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "abc") {
		t.Fatalf("unlisted input value leaked: %s", raw)
	}
	codex := SummarizeApproval(ProviderCodex, PendingApproval{Method: "item/commandExecution/requestApproval", Params: json.RawMessage(`{"itemId":"i1","command":"ls -la","cwd":"/workspace","reason":"needs network"}`)})
	if codex.Command != "ls -la" || codex.Cwd != "/workspace" || codex.Reason != "needs network" || codex.ItemID != "i1" {
		t.Fatalf("codex summary %+v", codex)
	}
}

// hangGuard fires only when a step that cannot fail to happen hangs. These
// waits have no timing condition of their own; a short wall-clock guard made
// them fail on a loaded machine, so the guard is the test's deadline.
func hangGuard(t *testing.T) <-chan time.Time {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		return time.After(time.Until(deadline) - 5*time.Second)
	}
	return time.After(time.Minute)
}
