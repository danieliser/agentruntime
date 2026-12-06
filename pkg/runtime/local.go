package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"

	"github.com/danieliser/agentruntime/pkg/materialize"
)

// LocalRuntime spawns agent processes as local OS subprocesses.
type LocalRuntime struct{}

// NewLocalRuntime creates a new local runtime.
func NewLocalRuntime() *LocalRuntime {
	return &LocalRuntime{}
}

func (r *LocalRuntime) Name() string                    { return "local" }
func (r *LocalRuntime) Cleanup(_ context.Context) error { return nil }

// Spawn starts a local subprocess with the given configuration.
func (r *LocalRuntime) Spawn(ctx context.Context, cfg SpawnConfig) (ProcessHandle, error) {
	if len(cfg.Cmd) == 0 {
		return nil, &SpawnError{Reason: "cmd is empty"}
	}

	var command, env []string
	var err error
	cleanup := func() error { return nil }
	if restrictedLocalRequest(cfg) {
		command, env, cleanup, err = prepareRestrictedLocal(cfg)
		if cleanup == nil {
			cleanup = func() error { return nil }
		}
	} else {
		command, err = prepareLocalCommand(cfg)
		if err == nil {
			env, err = buildSpawnEnv(requestEnv(cfg))
		}
	}
	if err != nil {
		return nil, &SpawnError{Reason: "provider configuration", Err: errors.Join(err, cleanup())}
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir = cfg.WorkDir
	configureLocalProcessGroup(cmd)

	if cfg.SessionFilesDir != "" {
		dirs, err := prepareSessionFiles(cfg.SessionFilesDir)
		if err != nil {
			return nil, &SpawnError{Reason: "session files", Err: errors.Join(err, cleanup())}
		}
		env = append(env, outputsEnv+"="+dirs.outputs, mediaEnv+"="+dirs.media)
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &SpawnError{Reason: "stdin pipe", Err: errors.Join(err, cleanup())}
	}
	stdout, stdoutWriter := io.Pipe()
	stderr, stderrWriter := io.Pipe()
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		_ = stderr.Close()
		_ = stderrWriter.Close()
		return nil, &SpawnError{Reason: "start", Err: errors.Join(err, cleanup())}
	}

	raw := make(chan ExitResult, 1)
	h := &localHandle{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
		raw:    raw,
	}

	go func() {
		waitErr := cmd.Wait()
		_ = stdoutWriter.Close()
		_ = stderrWriter.Close()
		code := 0
		if waitErr != nil {
			if exitErr, ok := waitErr.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
				waitErr = nil // non-zero exit is not an error
			}
		}
		raw <- ExitResult{Code: code, Err: errors.Join(waitErr, cleanup())}
	}()
	go h.fanoutLoop()

	return h, nil
}

func prepareLocalCommand(cfg SpawnConfig) ([]string, error) {
	command := append([]string(nil), cfg.Cmd...)
	args, err := materialize.PrepareLocalMCP(cfg.Request)
	if err != nil {
		return nil, err
	}
	return append(command, args...), nil
}

// Recover returns an empty slice — local processes don't survive daemon restarts.
func (r *LocalRuntime) Recover(_ context.Context) ([]ProcessHandle, error) {
	return nil, nil
}

// localHandle wraps an os/exec.Cmd into the ProcessHandle interface.
// Wait() fans out the single process-exit event to multiple callers.
type localHandle struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	// raw is written exactly once by the cmd.Wait goroutine.
	raw chan ExitResult

	// fanout guards subscriber list and cached result.
	fanMu  sync.Mutex
	fanSub []chan ExitResult
	fanRes *ExitResult
}

// fanoutLoop drains raw once, caches the result, and broadcasts to all subscribers.
func (h *localHandle) fanoutLoop() {
	result := <-h.raw
	h.fanMu.Lock()
	h.fanRes = &result
	subs := h.fanSub
	h.fanSub = nil
	h.fanMu.Unlock()
	for _, ch := range subs {
		ch <- result
	}
}

func (h *localHandle) Stdin() io.WriteCloser { return h.stdin }
func (h *localHandle) Stdout() io.ReadCloser { return h.stdout }
func (h *localHandle) Stderr() io.ReadCloser { return h.stderr }

// Wait returns a channel that receives the process exit result exactly once.
// Safe to call multiple times — each caller gets its own channel.
func (h *localHandle) Wait() <-chan ExitResult {
	ch := make(chan ExitResult, 1)
	h.fanMu.Lock()
	if h.fanRes != nil {
		// Already exited — deliver immediately.
		ch <- *h.fanRes
		h.fanMu.Unlock()
		return ch
	}
	h.fanSub = append(h.fanSub, ch)
	h.fanMu.Unlock()
	return ch
}

func (h *localHandle) Kill() error {
	if h.cmd.Process != nil {
		return killLocalProcessGroup(h.cmd)
	}
	return nil
}

func (h *localHandle) PID() int {
	if h.cmd.Process != nil {
		return h.cmd.Process.Pid
	}
	return 0
}

func (h *localHandle) RecoveryInfo() *RecoveryInfo { return nil }

func (h *localHandle) RuntimeID() string {
	if pid := h.PID(); pid > 0 {
		return fmt.Sprintf("pid:%d", pid)
	}
	return ""
}

func (*localHandle) NativeStdio() bool { return true }

// SpawnError wraps errors from the spawn process.
type SpawnError struct {
	Reason string
	Err    error
}

func (e *SpawnError) Error() string {
	if e.Err != nil {
		return "spawn: " + e.Reason + ": " + e.Err.Error()
	}
	return "spawn: " + e.Reason
}

func (e *SpawnError) Unwrap() error { return e.Err }
