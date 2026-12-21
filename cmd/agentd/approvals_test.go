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
