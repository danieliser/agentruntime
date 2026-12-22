package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/danieliser/agentruntime/pkg/api"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

func approvalTimeoutOption(flags *flag.FlagSet) *time.Duration {
	return flags.Duration("approval-timeout", nativeprotocol.DefaultApprovalTimeout,
		"How long a provider approval request waits for a decision before AgentD declines it (1s to 24h; sessions may set approval_timeout)")
}

// configuredApprovalTimeout applies AGENTD_APPROVAL_TIMEOUT over the flag.
func configuredApprovalTimeout(flagValue time.Duration) (time.Duration, error) {
	value := flagValue
	if raw := os.Getenv("AGENTD_APPROVAL_TIMEOUT"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("AGENTD_APPROVAL_TIMEOUT must be a duration such as 30m")
		}
		value = parsed
	}
	if err := api.ValidateApprovalTimeout(value); err != nil {
		return 0, err
	}
	return value, nil
}
