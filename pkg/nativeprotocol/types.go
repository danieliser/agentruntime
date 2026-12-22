// Package nativeprotocol defines AgentD's provider-native JSON transport and
// derives stable semantic views without replacing the original record bytes.
package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Provider identifies a native provider protocol.
type Provider string

const (
	ProviderClaude Provider = "claude"
	ProviderCodex  Provider = "codex"
)

// Stream keeps provider stdout and runtime stderr as separate authorities.
type Stream string

const (
	StreamProviderStdout Stream = "provider_stdout"
	StreamRuntimeStderr  Stream = "runtime_stderr"
)

// InputKind identifies a caller command on a native provider connection.
type InputKind string

const (
	InputPrompt    InputKind = "prompt"
	InputSteer     InputKind = "steer"
	InputInterrupt InputKind = "interrupt"
	InputApproval  InputKind = "approval"
)

// Input is one typed provider command. ProviderID is Claude's session ID or
// Codex's thread ID; TurnID is required only where the provider requires it.
type Input struct {
	Kind          InputKind
	Text          string
	ProviderID    string
	TurnID        string
	RequestID     json.RawMessage
	ApprovalAllow bool
	Policy        InputPolicy
	OutputSchema  json.RawMessage
}

// InputPolicy carries the already-admitted provider enforcement settings.
// It contains no product authority and cannot be widened by provider output.
type InputPolicy struct {
	// PermissionProfile selects a named, read-confined provider profile.
	PermissionProfile string

	// WorkDir is provider-visible: the host project locally, /workspace in Docker.
	WorkDir string

	// AllowLocalEnvironment is derived by the host only for coding workers.
	// Web-only enforcement retains an empty environment selection.
	AllowLocalEnvironment bool
	Enforced              bool
	ApprovalPolicy        string
	Filesystem            string
	NetworkAccess         bool
}

// DerivedEvent is the query-friendly view of one exact native record.
type DerivedEvent struct {
	Type       string
	Payload    json.RawMessage
	ProviderID string
	TurnID     string
}

// Record is one exact line read from a native transport.
type Record struct {
	// RuntimeName is supplied by AgentD, never decoded from provider JSON.
	RuntimeName string
	Provider    Provider
	Stream      Stream
	Ordinal     int64
	Timestamp   time.Time
	Raw         []byte
	// Set only by transport after a complete local steer write; never from provider JSON.
	SupersededBySteer bool
	// Approval is set by transport when this record opened a new pending
	// approval. It describes AgentD's clock, not provider data.
	Approval *PendingApproval
	// ApprovalEnded is set when this record withdrew a pending approval.
	ApprovalEnded *ApprovalOutcome
}

// Exit is the process-level terminal result.
type Exit struct {
	Code        int
	Signal      string
	OOMKilled   bool
	ErrorDetail string
	StartedAt   time.Time
	EndedAt     time.Time
	Err         error
}

// RecoveryMetadata identifies the runtime incarnation behind a transport.
type RecoveryMetadata struct {
	RuntimeName string
	SessionID   string
	Generation  int64
	RuntimeID   string
}

// BootstrapRequest initializes a provider-native connection and optionally
// reopens an existing provider session/thread before input is sent.
type BootstrapRequest struct {
	ProviderID    string
	ClientName    string
	ClientVersion string
	// Reconnect attaches to an app-server process that AgentD initialized
	// previously. It restores local correlation state without replaying the
	// provider handshake on the already-running process.
	Reconnect    bool
	Policy       InputPolicy
	OutputSchema json.RawMessage
}

// ProcessIO is the already-created process/container connection used by the
// protocol transport. Runtime creation remains owned by the runtime package.
type ProcessIO struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser
	Wait   <-chan Exit
	Kill   func() error
}

// Adapter owns only provider wire encoding and derived-event decoding.
type Adapter interface {
	Provider() Provider
	Encode(Input) ([][]byte, error)
	Decode([]byte) (DerivedEvent, error)
}

// Transport is the single NAT-201 runtime-neutral native connection contract.
type Transport interface {
	Start(context.Context) error
	Bootstrap(context.Context, BootstrapRequest) error
	Send(context.Context, Input) error
	Interrupt(context.Context) error
	Records() <-chan Record
	Stderr() <-chan Record
	Wait() <-chan Exit
	RecoveryMetadata() RecoveryMetadata
	Close() error
}

// ErrorCode is a stable native-protocol failure classification.
type ErrorCode string

const (
	CodeInvalidArgument ErrorCode = "invalid_argument"
	CodeInvalidState    ErrorCode = "invalid_state"
	CodeEncode          ErrorCode = "encode_failed"
	CodeDecode          ErrorCode = "decode_failed"
	CodeTransport       ErrorCode = "transport_failed"
	// CodeExpired refuses a response to a request whose clock ran out; AgentD
	// declines it, and nothing was written for the refused response.
	CodeExpired ErrorCode = "expired"
)

// Error is returned at native protocol boundaries instead of requiring string
// matching by callers.
type Error struct {
	Code    ErrorCode
	Op      string
	Message string
	Err     error
}

func (err *Error) Error() string {
	if err == nil {
		return "<nil>"
	}
	if err.Err != nil {
		return fmt.Sprintf("%s: %s: %s: %v", err.Op, err.Code, err.Message, err.Err)
	}
	return fmt.Sprintf("%s: %s: %s", err.Op, err.Code, err.Message)
}

func (err *Error) Unwrap() error { return err.Err }

func newError(code ErrorCode, op, message string, cause error) error {
	return &Error{Code: code, Op: op, Message: message, Err: cause}
}

// ClaimedError marks a failure that came after a transport took a request
// out of its pending set to answer it. The request is gone either way: the
// caller must record its outcome as delivery unknown.
type ClaimedError struct{ Err error }

func (err *ClaimedError) Error() string { return err.Err.Error() }
func (err *ClaimedError) Unwrap() error { return err.Err }

// RequestClaimed reports whether a DecideApproval or AnswerQuestion error
// came after the transport claimed the request. Such a request is no longer
// pending, will not expire and will not be cancelled at session end, so its
// only outcome is the one the caller records. Any other error left the
// request exactly as it was.
func RequestClaimed(err error) bool {
	var claimed *ClaimedError
	return errors.As(err, &claimed)
}

func policyWorkDir(policy InputPolicy) string {
	if policy.WorkDir != "" {
		return policy.WorkDir
	}
	return "/workspace"
}
