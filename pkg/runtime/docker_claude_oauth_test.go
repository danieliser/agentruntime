//go:build unix

package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/credentials"
)

const dockerOAuthSentinel = "sk-ant-oat01-docker-sentinel"

func placeDaemonOAuthToken(t *testing.T, dataDir string) {
	t.Helper()
	path := credentials.ClaudeOAuthTokenPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(dockerOAuthSentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDockerClaudeReceivesDaemonOAuthTokenOnlyThroughEnvFile(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	placeDaemonOAuthToken(t, dataDir)
	rt := NewDockerRuntime(DockerConfig{Image: "agent:test", DataDir: dataDir})
	spec, err := rt.prepareRun(SpawnConfig{
		Cmd: []string{"claude", "--print"}, SessionID: "oauth-env-file",
		Request: &apischema.SessionRequest{Agent: "claude", Env: map[string]string{"VISIBLE_VAR": "ok"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer spec.cleanup()
	if strings.Contains(strings.Join(spec.args, " "), dockerOAuthSentinel) {
		t.Fatal("OAuth token appeared in docker run arguments")
	}
	envBytes, err := os.ReadFile(flagValue(spec.args, "--env-file"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), credentials.ClaudeOAuthTokenEnv+"="+dockerOAuthSentinel+"\n") {
		t.Fatalf("env file lacks the daemon OAuth token")
	}
	if !strings.Contains(string(envBytes), "VISIBLE_VAR=ok\n") {
		t.Fatal("caller env lost when daemon token was added")
	}
	claudeDir := containerMountHost(spec.args, "/home/agent/.claude")
	assertTreeLacks(t, claudeDir, dockerOAuthSentinel)
}

func TestDockerSpawnRemovesEnvFileOnceContainerIsCreated(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	placeDaemonOAuthToken(t, dataDir)
	installFakeDocker(t, fmt.Sprintf(`#!/bin/sh
set -eu
state_dir=%q
printf '%%s\n' "$*" >>"$state_dir/commands"
case "$1" in
  image) printf 'sha256:oauth-image\n' ;;
  network)
    if [ "$2" = "connect" ]; then exit 0; fi
    [ "$2" = "inspect" ]
    ;;
  inspect)
    if [ "$3" = "{{json .State}}" ]; then
      printf '%%s\n' '{"Status":"exited","Running":false,"OOMKilled":false,"Dead":false,"ExitCode":0,"Error":"","StartedAt":"2026-12-05T12:00:00Z","FinishedAt":"2026-12-05T12:00:01Z"}'
    elif [ "${5-}" = "{{.Image}}" ] || [ "$3" = "{{.Image}}" ]; then
      printf 'sha256:oauth-image\n'
    else
      printf 'true\n'
    fi
    ;;
  run)
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "--env-file" ]; then printf '%%s\n' "$2" >"$state_dir/env-file-path"; fi
      shift
    done
    printf 'container-oauth\n'
    ;;
  attach) while IFS= read -r input; do :; done ;;
  logs) ;;
  wait) printf '0\n' ;;
  kill) ;;
  *) echo "unexpected docker command: $*" >&2; exit 2 ;;
esac
`, stateDir))

	rt := NewDockerRuntime(DockerConfig{Image: "agent:test", DataDir: dataDir})
	handle, err := rt.Spawn(context.Background(), SpawnConfig{
		SessionID: "oauth-spawn", AgentName: "claude", Cmd: []string{"claude", "--print"},
		Request: &apischema.SessionRequest{Agent: "claude"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	_ = handle.Stdin().Close()
	<-handle.Wait()

	pathBytes, err := os.ReadFile(filepath.Join(stateDir, "env-file-path"))
	if err != nil {
		t.Fatalf("docker run never received --env-file: %v", err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(pathBytes))); !os.IsNotExist(err) {
		t.Fatalf("env file with the provider secret outlived docker run: %v", err)
	}
	commands, err := os.ReadFile(filepath.Join(stateDir, "commands"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), dockerOAuthSentinel) {
		t.Fatal("OAuth token appeared on a docker command line")
	}
	assertTreeLacks(t, dataDir, dockerOAuthSentinel, credentials.ClaudeOAuthTokenPath(dataDir))
}

// assertTreeLacks fails when any file under root, other than the excepted
// paths, contains needle.
func assertTreeLacks(t *testing.T, root, needle string, except ...string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		for _, skip := range except {
			if path == skip {
				return nil
			}
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(contents), needle) {
			t.Fatalf("secret persisted in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
