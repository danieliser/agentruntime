// Package runtime defines the Runtime interface for spawning and managing
// agent processes across different execution environments.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
)

// Runtime is the core abstraction for agent process execution. Each runtime
// implementation knows how to spawn processes in its environment (local OS,
// Docker container, SSH host) and recover orphaned sessions from a previous
// daemon run.
type Runtime interface {
	// Spawn creates a new agent process with the given configuration.
	// Returns a ProcessHandle for interacting with the process stdio.
	Spawn(ctx context.Context, cfg SpawnConfig) (ProcessHandle, error)

	// Recover finds any orphaned sessions from a previous daemon run
	// and returns handles to them. This enables session continuity
	// across daemon restarts for runtimes that support it.
	Recover(ctx context.Context) ([]ProcessHandle, error)

	// Name returns the runtime identifier ("local", "docker", "ssh").
	Name() string

	// Cleanup performs graceful teardown of runtime-managed infrastructure
	// (e.g., proxy containers, networks). Safe to call even if nothing was started.
	Cleanup(ctx context.Context) error
}

// AdmissionChecker proves that a runtime can accept work before AgentD writes
// a durable logical-session admission. Implementations must be read-only and
// bounded by the caller context.
type AdmissionChecker interface {
	CheckAdmission(context.Context) error
}

// RequestAdmissionChecker proves that a concrete request can be accepted by
// the runtime before AgentD writes a durable logical-session admission.
// Implementations may use bounded, immediately-cleaned probes when static
// validation cannot prove an external runtime contract such as bind mounts.
type RequestAdmissionChecker interface {
	CheckRequestAdmission(context.Context, SpawnConfig) error
}

// RequestAdmissionError identifies a caller-controlled field that the runtime
// cannot honor. API adapters expose this as an invalid-argument response rather
// than admitting work that can only fail asynchronously.
type RequestAdmissionError struct {
	Field string
	Value string
	Err   error
}

func (err *RequestAdmissionError) Error() string {
	if err == nil {
		return "runtime request is not admissible"
	}
	if err.Err == nil {
		return fmt.Sprintf("%s %q is not usable by the runtime", err.Field, err.Value)
	}
	return fmt.Sprintf("%s %q is not usable by the runtime: %v", err.Field, err.Value, err.Err)
}

func (err *RequestAdmissionError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

// AdmissionReporter returns the verified, non-secret runtime identity captured
// by the same probe used for admission.
type AdmissionReporter interface {
	CheckAdmissionReport(context.Context) (AdmissionReport, error)
}

type AdmissionReport struct {
	Docker *DockerAdmissionReport `json:"docker,omitempty"`
}

// Prewarmer prepares reusable runtime infrastructure before work arrives.
// Implementations must be idempotent and safe for periodic revalidation.
type Prewarmer interface {
	Prewarm(context.Context) error
}

// EphemeralSessionReleaser is implemented by runtimes that retain resources
// only until AgentD commits the immutable terminal receipt.
type EphemeralSessionReleaser interface {
	ReleaseSession(ctx context.Context, sessionID string) error
}

// TerminalContainerReleaser removes only a terminal runtime container and its
// per-launch materialization. Provider conversation volumes remain intact for
// cold resume or portable export.
type TerminalContainerReleaser interface {
	ReleaseContainer(ctx context.Context, sessionID string) error
}

// SessionStatePurger removes what a runtime keeps for one terminal session:
// its containers, per-launch materialization and policy objects, and its
// provider-state volume unless keepVolume is set. dryRun only reports.
type SessionStatePurger interface {
	PurgeSessionState(ctx context.Context, sessionID string, keepVolume, dryRun bool) (SessionPurgeReport, error)
}

// SessionPurgeReport names the runtime objects a purge removed.
type SessionPurgeReport struct {
	Containers []string `json:"containers,omitempty"`
	Volumes    []string `json:"volumes,omitempty"`
}

// StoppedContainerPruner removes only AgentD-labeled containers that Docker
// proves have been stopped since before the supplied cutoff.
type StoppedContainerPruner interface {
	PruneStoppedContainers(ctx context.Context, finishedBefore time.Time) (int, error)
}

// ErrProviderStateMissing reports an export of a volume that does not exist.
var ErrProviderStateMissing = errors.New("provider state volume does not exist")

// PortableProviderState moves only the provider's resumable conversation
// directory between a named volume and a caller-owned tar stream.
type PortableProviderState interface {
	ExportProviderState(ctx context.Context, agent, volumeName string, writer io.Writer) error
	ImportProviderState(ctx context.Context, agent, volumeName string, reader io.Reader) error
	RemoveProviderState(ctx context.Context, volumeName string) error
}

// EgressFailureInspector attributes a provider bootstrap failure to a denied
// CONNECT host when policy-scoped diagnostics were enabled.
type EgressFailureInspector interface {
	InspectEgressFailure(ctx context.Context, cfg SpawnConfig) error
}

// SpawnConfig holds the parameters for spawning an agent process.
type SpawnConfig struct {
	// DataDir is the private AgentD root for durable provider materialization.
	DataDir string

	// SessionID identifies the owning session and is used for container naming/labels.
	SessionID string

	// Generation and idempotency fields label reconstructable durable work.
	Generation          int64
	IdempotencyKey      string
	RequestHash         string
	ExecutionPolicyHash string
	ImageReference      string
	ImageDigest         string
	SandboxProfile      string

	// AgentName identifies the agent type ("claude", "codex").
	AgentName string

	// Cmd is the command and arguments to execute.
	Cmd []string

	// Prompt is the initial user prompt for runtimes that deliver turns over a
	// control channel instead of embedding them in Cmd.
	Prompt string

	// Model overrides the agent's default model (e.g. "claude-opus-5-5").
	Model string

	// Env is additional environment variables for the process.
	Env map[string]string

	// WorkDir is the working directory for the process.
	WorkDir string

	// TaskID is the unique identifier for this task, used for session naming.
	TaskID string

	// Request carries the full session request for runtimes that need mounts,
	// container resources, or agent-config materialization.
	Request *apischema.SessionRequest

	// SessionFilesDir is the daemon-selected root for session outputs and media.
	SessionFilesDir string

	// SessionDir points to a location where runtimes can publish the host path
	// to any materialized per-session files they create.
	SessionDir *string

	// VolumeName is the Docker volume name to mount (for persistent sessions).
	// If empty, a new volume is created based on SessionID.
	VolumeName string

	// PTY requests a pseudo-terminal allocation. Not all runtimes support this.
	PTY bool
}

// RuntimeIdentifiedHandle exposes the stable runtime process/container ID
// needed to persist a reconstructable generation.
type RuntimeIdentifiedHandle interface {
	RuntimeID() string
}

// RuntimeImageIdentifiedHandle exposes the immutable image/binary digest that
// produced a concrete runtime generation.
type RuntimeImageIdentifiedHandle interface {
	RuntimeImageDigest() string
}

// RuntimeImageReferencedHandle exposes the exact configured image reference
// selected for a concrete runtime generation.
type RuntimeImageReferencedHandle interface {
	RuntimeImageReference() string
}

// NativeStdioHandle marks a process handle whose stdio is the provider's exact
// native protocol.
type NativeStdioHandle interface {
	NativeStdio() bool
}

// ProcessHandle provides access to a running agent process's stdio streams
// and lifecycle.
type ProcessHandle interface {
	// Stdin returns a writer connected to the process's standard input.
	Stdin() io.WriteCloser

	// Stdout returns a reader connected to the process's standard output.
	Stdout() io.ReadCloser

	// Stderr returns a reader connected to the process's standard error.
	// Returns nil if the process is using a PTY (stderr merged into stdout).
	Stderr() io.ReadCloser

	// Wait returns a channel that receives the exit result when the process terminates.
	Wait() <-chan ExitResult

	// Kill terminates the process immediately.
	Kill() error

	// PID returns the OS process ID. Returns 0 if not applicable (e.g., remote runtime).
	PID() int

	// RecoveryInfo returns metadata captured during orphan recovery.
	// Non-recovered handles should return nil.
	RecoveryInfo() *RecoveryInfo
}

// Compile-time interface assertions.
var (
	_ Runtime                 = (*LocalRuntime)(nil)
	_ Runtime                 = (*DockerRuntime)(nil)
	_ RequestAdmissionChecker = (*DockerRuntime)(nil)
	_ ProcessHandle           = (*localHandle)(nil)
	_ ProcessHandle           = (*dockerHandle)(nil)
	_ ProcessHandle           = (*nativeDockerHandle)(nil)
	_ ProcessHandle           = (*recoveredDockerHandle)(nil)
)

// ExitResult holds the outcome of a process termination.
type ExitResult struct {
	// Code is the process exit code. 0 indicates success.
	Code int

	// Err is any error encountered waiting for the process, distinct from a non-zero exit code.
	Err error

	// ErrorDetail contains runtime-specific terminal detail, if present.
	ErrorDetail string

	// FailureReason is a stable AgentD-owned terminal reason such as
	// structured_output_invalid. It is never inferred from provider text.
	FailureReason string

	// ArtifactHash identifies the exact validated final-output bytes committed
	// immediately before the terminal event.
	ArtifactHash string

	// Signal records a process signal only when the runtime has evidence beyond
	// an ambiguous conventional exit code (for example, OOMKilled plus 137).
	Signal string

	// OOMKilled is durable Docker proof that the kernel OOM killer terminated
	// the container; exit code 137 alone is not sufficient proof.
	OOMKilled bool

	// StartedAt and EndedAt are runtime-observed lifecycle timestamps.
	StartedAt time.Time
	EndedAt   time.Time
}

// RecoveryInfo carries stable identifiers for a recovered process handle.
type RecoveryInfo struct {
	SessionID      string
	TaskID         string
	AgentName      string
	Generation     int64
	IdempotencyKey string
	RequestHash    string
	ImageReference string
	ImageDigest    string
	SandboxProfile string
}
