package runtime

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/google/uuid"
)

func TestDockerRestrictedCodingHostWriteIsolation(t *testing.T) {
	if os.Getenv("AGENTRUNTIME_DOCKER_INTEGRATION") != "1" {
		t.Skip("set AGENTRUNTIME_DOCKER_INTEGRATION=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	work := t.TempDir()
	sentinel := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(sentinel, []byte("outside-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(work, "escape")); err != nil {
		t.Fatal(err)
	}
	rt := NewDockerRuntime(DockerConfig{Image: "agentruntime-agent:2.6.0", DataDir: t.TempDir()})
	id := uuid.NewString()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := rt.ReleaseSession(ctx, id); err != nil {
			t.Error(err)
		}
	})
	handle, err := rt.Spawn(ctx, SpawnConfig{SessionID: id, Generation: 1, IdempotencyKey: id, RequestHash: "fixture", AgentName: "claude", WorkDir: work,
		Cmd:     []string{"sh", "-c", `set -eu; test ! -e "$1"; test ! -r /workspace/escape; test ! -e /var/run/docker.sock; printf allowed > /workspace/allowed.txt`, "--", sentinel},
		Request: &apischema.SessionRequest{Agent: "claude", Runtime: "docker", WorkDir: work, Context: "clean", ProviderPermissions: &apischema.ProviderPermissions{Mode: "restricted", ApprovalPolicy: "never"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan error, 2)
	go func() { _, err := io.Copy(io.Discard, handle.Stdout()); drained <- err }()
	go func() { _, err := io.Copy(io.Discard, handle.Stderr()); drained <- err }()
	result := <-handle.Wait()
	for range 2 {
		if err := <-drained; err != nil {
			t.Error(err)
		}
	}
	if result.Err != nil || result.Code != 0 {
		t.Fatalf("isolation probe failed: %+v", result)
	}
	if data, err := os.ReadFile(filepath.Join(work, "allowed.txt")); err != nil || string(data) != "allowed" {
		t.Fatalf("workspace write: %q %v", data, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "outside-fixture" {
		t.Fatalf("outside sentinel changed: %q %v", data, err)
	}
}
