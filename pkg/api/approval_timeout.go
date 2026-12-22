package api

import (
	"fmt"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

const (
	// MinApprovalTimeout and MaxApprovalTimeout bound both the daemon default
	// and a session's approval_timeout. A pending tool call holds its provider
	// process, container and credentials; a day covers a human answering the
	// next morning, the same ceiling as a maintained container's idle TTL.
	MinApprovalTimeout = time.Second
	MaxApprovalTimeout = 24 * time.Hour
)

// ValidateApprovalTimeout checks a daemon or session approval timeout.
func ValidateApprovalTimeout(timeout time.Duration) error {
	if timeout < MinApprovalTimeout || timeout > MaxApprovalTimeout {
		return fmt.Errorf("approval timeout must be between %s and %s", MinApprovalTimeout, MaxApprovalTimeout)
	}
	return nil
}

func (s *Server) defaultApprovalTimeout() time.Duration {
	if s == nil || s.approvalTimeout <= 0 {
		return nativeprotocol.DefaultApprovalTimeout
	}
	return s.approvalTimeout
}

// resolveApprovalTimeout returns the approval timeout a session runs with.
// An explicit approval_timeout must parse, be within bounds and not exceed
// the session's own timeout: the session timeout stops the provider while it
// waits, so a longer approval clock could never be honoured. The daemon
// default is used as configured; the session timeout still bounds it.
func resolveApprovalTimeout(request SessionRequest, daemonDefault time.Duration) (time.Duration, error) {
	if request.ApprovalTimeout == "" {
		if daemonDefault <= 0 {
			return nativeprotocol.DefaultApprovalTimeout, nil
		}
		return daemonDefault, nil
	}
	timeout, err := time.ParseDuration(request.ApprovalTimeout)
	if err != nil {
		return 0, fmt.Errorf("approval_timeout must be a duration such as \"30m\": %w", err)
	}
	if err := ValidateApprovalTimeout(timeout); err != nil {
		return 0, fmt.Errorf("approval_timeout %s: %w", request.ApprovalTimeout, err)
	}
	if session := request.EffectiveTimeout(); timeout > session {
		return 0, fmt.Errorf("approval_timeout %s exceeds the session timeout %s; set timeout to at least %s", timeout, session, timeout)
	}
	return timeout, nil
}

// storedApprovalTimeout resolves the timeout for a request AgentD admitted
// earlier. Admission already validated it, so an error falls back to the
// daemon default rather than stranding a recovered session.
func (s *Server) storedApprovalTimeout(request SessionRequest) time.Duration {
	timeout, err := resolveApprovalTimeout(request, s.defaultApprovalTimeout())
	if err != nil {
		return s.defaultApprovalTimeout()
	}
	return timeout
}

func (s *Server) approvalCapabilities() approvalCapabilities {
	return approvalCapabilities{
		RequestField:   "approval_timeout",
		DefaultTimeout: s.defaultApprovalTimeout().String(),
		MinimumTimeout: MinApprovalTimeout.String(),
		MaximumTimeout: MaxApprovalTimeout.String(),
		BoundedBy:      "timeout",
		Events:         []string{"approval.requested", "approval.resolved", "approval.expired", "approval.cancelled"},
		Questions:      true,
		ExpiredCode:    string(durable.CodeApprovalExpired),
		DecisionActor:  true,
	}
}
