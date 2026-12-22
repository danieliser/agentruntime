package main

import (
	"flag"
	"testing"
	"time"
)

func TestConfiguredApprovalTimeout(t *testing.T) {
	t.Setenv("AGENTD_APPROVAL_TIMEOUT", "")
	flags := flag.NewFlagSet("agentd", flag.ContinueOnError)
	option := approvalTimeoutOption(flags)
	if got, err := configuredApprovalTimeout(*option); err != nil || got != 5*time.Minute {
		t.Fatalf("default = %s, %v", got, err)
	}
	if err := flags.Parse([]string{"--approval-timeout", "2h"}); err != nil {
		t.Fatal(err)
	}
	if got, err := configuredApprovalTimeout(*option); err != nil || got != 2*time.Hour {
		t.Fatalf("flag = %s, %v", got, err)
	}
	t.Setenv("AGENTD_APPROVAL_TIMEOUT", "45m")
	if got, err := configuredApprovalTimeout(*option); err != nil || got != 45*time.Minute {
		t.Fatalf("env = %s, %v", got, err)
	}
	for _, bad := range []string{"soon", "25h", "0s"} {
		t.Setenv("AGENTD_APPROVAL_TIMEOUT", bad)
		if _, err := configuredApprovalTimeout(*option); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestConfiguredQuestionTimeout(t *testing.T) {
	t.Setenv("AGENTD_QUESTION_TIMEOUT", "")
	flags := flag.NewFlagSet("agentd", flag.ContinueOnError)
	option := questionTimeoutOption(flags)
	if got, err := configuredQuestionTimeout(*option); err != nil || got != 0 {
		t.Fatalf("default = %s, %v (want 0: the approval timeout)", got, err)
	}
	if err := flags.Parse([]string{"--question-timeout", "3h"}); err != nil {
		t.Fatal(err)
	}
	if got, err := configuredQuestionTimeout(*option); err != nil || got != 3*time.Hour {
		t.Fatalf("flag = %s, %v", got, err)
	}
	t.Setenv("AGENTD_QUESTION_TIMEOUT", "0")
	if got, err := configuredQuestionTimeout(*option); err != nil || got != 0 {
		t.Fatalf("env 0 = %s, %v", got, err)
	}
	for _, bad := range []string{"soon", "25h", "500ms"} {
		t.Setenv("AGENTD_QUESTION_TIMEOUT", bad)
		if _, err := configuredQuestionTimeout(*option); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
