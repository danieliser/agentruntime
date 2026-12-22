package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func approvalStreamEvent(kind, payload string) streamEvent {
	return streamEvent{Sequence: 1, Type: kind, Payload: json.RawMessage(payload)}
}

func TestWaitMatchesApprovalEvents(t *testing.T) {
	for _, test := range []struct {
		kind, payload, want string
	}{
		{"approval.requested", `{"request_id":"r1"}`, "approval"},
		{"approval.resolved", `{"request_id":"r1"}`, ""},
		{"approval.expired", `{"request_id":"r1"}`, ""},
		{"control.approval.request", `{"provider":"codex","native_method":"item/commandExecution/requestApproval"}`, "approval"},
		{"control.approval.request", `{"provider":"claude","native_type":"control_request","request":{"subtype":"can_use_tool"}}`, "approval"},
		// Claude uses control_request for more than tool approvals.
		{"control.approval.request", `{"provider":"claude","native_type":"control_request","request":{"subtype":"hook_callback"}}`, ""},
	} {
		if got := matchingReason(approvalStreamEvent(test.kind, test.payload)); got != test.want {
			t.Errorf("%s %s: %q, want %q", test.kind, test.payload, got, test.want)
		}
	}
}

func TestApprovalEventSummaries(t *testing.T) {
	requested := approvalStreamEvent("approval.requested", `{"request_id":"r1","method":"can_use_tool","expires_at":"2026-12-21T18:05:00Z","summary":{"tool_name":"Bash","command":"echo hi"}}`)
	if got := summarySuffix(requested); got != `: "r1" Bash: echo hi (expires 2026-12-21T18:05:00Z)` {
		t.Fatalf("requested suffix %q", got)
	}
	got := summarizeEvents([]streamEvent{
		requested,
		approvalStreamEvent("approval.resolved", `{"request_id":"r1","decision":"decline","actor":"dana"}`),
		approvalStreamEvent("approval.expired", `{"request_id":7,"decision":"decline","provider_notified":true}`),
		approvalStreamEvent("approval.cancelled", `{"request_id":8,"reason":"provider_withdrew"}`),
	}, false)
	for _, want := range []string{
		`[approval.requested "r1" Bash: echo hi (expires 2026-12-21T18:05:00Z)]`,
		`[approval.resolved "r1" decline by dana]`,
		`[approval.expired 7 declined by agentd]`,
		`[approval.cancelled 8 provider_withdrew]`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestQuestionEventSummaries(t *testing.T) {
	// A question also has approval.requested, which is what wait matches; the
	// question.* events are shown but never wake a wait a second time.
	if got := matchingReason(approvalStreamEvent("question.requested", `{"request_id":"q1"}`)); got != "" {
		t.Fatalf("question.requested matched %q", got)
	}
	got := summarizeEvents([]streamEvent{
		approvalStreamEvent("approval.requested", `{"request_id":"q1","kind":"question","summary":{"tool_name":"AskUserQuestion"}}`),
		approvalStreamEvent("question.requested", `{"request_id":"q1","expires_at":"2026-12-21T18:05:00Z","questions":[{"id":"1","question":"Which database?"},{"id":"2","question":"Extras?"}]}`),
		approvalStreamEvent("question.answered", `{"request_id":"q1","decision":"answer","actor":"dana","answers":{"1":["Postgres"],"2":["Cache"]}}`),
		approvalStreamEvent("question.answered", `{"request_id":"q2","decision":"decline","delivery_unknown":true}`),
		approvalStreamEvent("question.expired", `{"request_id":"q3"}`),
		approvalStreamEvent("question.cancelled", `{"request_id":"q4","reason":"agentd_restarted"}`),
	}, false)
	for _, want := range []string{
		`[approval.requested "q1" (question) AskUserQuestion]`,
		`[question.requested "q1" Which database? (+1 more) (expires 2026-12-21T18:05:00Z)]`,
		`[question.answered "q1" answered 2 by dana]`,
		`[question.answered "q2" decline (delivery unknown)]`,
		`[question.expired "q3" declined by agentd]`,
		`[question.cancelled "q4" agentd_restarted]`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestWaitNoticeNamesQuestions(t *testing.T) {
	questions := approvalList{Approvals: []json.RawMessage{json.RawMessage(`{"kind":"question"}`)}}
	mixed := approvalList{Approvals: []json.RawMessage{json.RawMessage(`{"kind":"question"}`), json.RawMessage(`{"kind":"approval"}`)}}
	old := approvalList{Approvals: []json.RawMessage{json.RawMessage(`{"request_id":1}`)}}
	if !onlyQuestions(questions) || onlyQuestions(mixed) || onlyQuestions(old) || onlyQuestions(approvalList{}) {
		t.Fatal("onlyQuestions")
	}
}
