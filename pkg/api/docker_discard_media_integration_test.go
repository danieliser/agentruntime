package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/danieliser/agentruntime/pkg/durable"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

// Set AGENTRUNTIME_DISCARD_MEDIA_IMAGE to a local provider image to scrub a
// real, throwaway provider-state volume. No provider is run.
func TestDockerDiscardMediaScrubsARealVolume(t *testing.T) {
	image := os.Getenv("AGENTRUNTIME_DISCARD_MEDIA_IMAGE")
	if image == "" {
		t.Skip("set AGENTRUNTIME_DISCARD_MEDIA_IMAGE to a local provider image")
	}
	ctx := context.Background()
	id := uuid.NewString()
	volume := "agentruntime-vol-" + id
	docker := runtime.NewDockerRuntime(runtime.DockerConfig{ClaudeImage: image, Image: image})
	t.Cleanup(func() { _ = docker.RemoveProviderState(context.Background(), volume) })

	frame := syntheticFrame(4096)
	encoded := base64.StdEncoding.EncodeToString(frame)
	line := `{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}}` + "\n"
	if err := docker.ImportProviderState(ctx, "claude", volume, bytes.NewReader(tarOf(t, "p/session.jsonl", line))); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	store, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	created, err := store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: id, IdempotencyKey: id, RequestHash: "fixture", Agent: "claude", Runtime: "docker",
		RequestManifest: []byte(`{"discard_media":true,"persist_session":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{dataDir: dataDir, durableStore: store, runtime: docker, runtimes: map[string]runtime.Runtime{"docker": docker}}
	if err := server.scrubProviderVolume(ctx, created.Session); err != nil {
		t.Fatal(err)
	}
	missing := created.Session
	missing.ID = uuid.NewString()
	if err := server.scrubProviderVolume(ctx, missing); err != nil {
		t.Fatalf("a volume that never existed: %v", err)
	}
	kept, err := exec.Command("docker", "run", "--rm", "--network", "none", "-v", volume+":/state:ro", "--entrypoint", "cat", image, "/state/p/session.jsonl").Output()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(kept, []byte(encoded[1000:1064])) || !bytes.Contains(kept, []byte("redacted by AgentD")) {
		t.Fatalf("volume not scrubbed: %d bytes", len(kept))
	}
}
