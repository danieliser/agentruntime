//go:build unix

package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
)

func TestSetProviderImagesSwapsOnlyNewSessionImages(t *testing.T) {
	rt := NewDockerRuntime(DockerConfig{Image: "agent:2.6.3", CodexImage: "agent-codex:2.6.3", ClaudeImage: "agent-claude:2.6.3"})
	if err := rt.SetProviderImages(map[string]string{"claude": "agent-claude:2.6.3-cc9.9.9"}); err != nil {
		t.Fatal(err)
	}
	claude := SpawnConfig{Request: &apischema.SessionRequest{Agent: "claude"}}
	if got := resolvedDockerImage(rt.imageConfig(), claude); got != "agent-claude:2.6.3-cc9.9.9" {
		t.Fatalf("new claude session image = %q", got)
	}
	codex := SpawnConfig{Request: &apischema.SessionRequest{Agent: "codex"}}
	if got := resolvedDockerImage(rt.imageConfig(), codex); got != "agent-codex:2.6.3" {
		t.Fatalf("codex image changed to %q", got)
	}
	// A session that already recorded its image keeps it after a swap.
	started := SpawnConfig{ImageReference: "agent-claude:2.6.3", Request: &apischema.SessionRequest{Agent: "claude"}}
	if got := resolvedDockerImage(rt.imageConfig(), started); got != "agent-claude:2.6.3" {
		t.Fatalf("started session image = %q", got)
	}
	if base := rt.BaseProviderImages()["claude"]; base != "agent-claude:2.6.3" {
		t.Fatalf("base image moved to %q", base)
	}
	if err := rt.SetProviderImages(map[string]string{"claude": ""}); err != nil {
		t.Fatal(err)
	}
	if got := rt.ProviderImages()["claude"]; got != "agent-claude:2.6.3" {
		t.Fatalf("reset image = %q", got)
	}
	if err := rt.SetProviderImages(map[string]string{"cursor": "x:1"}); err == nil {
		t.Fatal("unknown provider accepted")
	}
	if err := rt.SetProviderImages(map[string]string{"claude": "bad ref"}); err == nil {
		t.Fatal("reference with whitespace accepted")
	}
}

func TestProviderImageSwapIsRaceFree(t *testing.T) {
	rt := NewDockerRuntime(DockerConfig{Image: "agent:1", ClaudeImage: "claude:1"})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = rt.SetProviderImages(map[string]string{"claude": fmt.Sprintf("claude:%d-%d", i, j)})
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = resolvedDockerImage(rt.imageConfig(), SpawnConfig{Request: &apischema.SessionRequest{Agent: "claude"}})
				_ = rt.configuredImages()
			}
		}()
	}
	wg.Wait()
}

// A container started before an image swap keeps running on its image; the
// next durable session starts from the new one.
func TestDockerSpawnAfterImageSwapLeavesStartedSessionsAlone(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	installFakeDocker(t, fmt.Sprintf(`#!/bin/sh
set -eu
state_dir=%q
case "$1" in
  image) printf 'sha256:swap-image\n' ;;
  network)
    if [ "$2" = "connect" ]; then exit 0; fi
    [ "$2" = "inspect" ]
    ;;
  inspect)
    if [ "$3" = "{{json .State}}" ]; then
      printf '%%s\n' '{"Status":"running","Running":true,"OOMKilled":false,"Dead":false,"ExitCode":0,"Error":"","StartedAt":"2026-12-05T12:00:00Z","FinishedAt":"0001-01-01T00:00:00Z"}'
    elif [ "${5-}" = "{{.Image}}" ] || [ "$3" = "{{.Image}}" ]; then
      printf 'sha256:swap-image\n'
    else
      printf 'true\n'
    fi
    ;;
  run) printf '%%s\n' "$*" >>"$state_dir/runs"; printf 'container-%%s\n' "$(wc -l <"$state_dir/runs" | tr -d ' ')" ;;
  ps) printf 'container-1\n' ;;
  rm|kill|stop) printf '%%s\n' "$*" >>"$state_dir/stops" ;;
  attach) while IFS= read -r input; do :; done ;;
  logs) ;;
  wait) printf '0\n' ;;
  *) echo "unexpected docker command: $*" >&2; exit 2 ;;
esac
`, stateDir))

	rt := NewDockerRuntime(DockerConfig{Image: "agent:base", ClaudeImage: "agent-claude:base", DataDir: t.TempDir()})
	spawn := func(id string) ProcessHandle {
		t.Helper()
		handle, err := rt.Spawn(context.Background(), SpawnConfig{
			SessionID: id, AgentName: "claude", Cmd: []string{"claude", "--print"}, Generation: 1,
			Request: &apischema.SessionRequest{Agent: "claude"},
		})
		if err != nil {
			t.Fatalf("spawn %s: %v", id, err)
		}
		return handle
	}
	first := spawn("before-swap")
	if err := rt.SetProviderImages(map[string]string{"claude": "agent-claude:base-cc9.9.9"}); err != nil {
		t.Fatal(err)
	}
	second := spawn("after-swap")

	if ref, ok := first.(RuntimeImageReferencedHandle); ok && ref.RuntimeImageReference() != "agent-claude:base" {
		t.Fatalf("running session image changed to %q", ref.RuntimeImageReference())
	}
	if ref, ok := second.(RuntimeImageReferencedHandle); ok && ref.RuntimeImageReference() != "agent-claude:base-cc9.9.9" {
		t.Fatalf("new session image = %q", ref.RuntimeImageReference())
	}
	runs, err := os.ReadFile(filepath.Join(stateDir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(runs)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], " agent-claude:base ") || !strings.Contains(lines[1], " agent-claude:base-cc9.9.9 ") {
		t.Fatalf("docker run images:\n%s", runs)
	}
	if stops, err := os.ReadFile(filepath.Join(stateDir, "stops")); err == nil {
		t.Fatalf("image swap stopped or removed a container: %s", stops)
	}
	_ = first.Stdin().Close()
	_ = second.Stdin().Close()
}
