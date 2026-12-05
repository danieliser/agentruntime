//go:build unix

package cliupdate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeDockerCLI(t *testing.T) (DockerCLI, string) {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
dir=%q
printf '%%s\n' "$*" >>"$dir/commands"
case "$1" in
  build) cat >"$dir/dockerfile" ;;
  run) printf 'codex-cli 0.175.0\n' ;;
  image)
    case "$2" in
      ls) printf 'agentruntime-agent-codex:2.6.3-cx0.175.0 sha256:aaa\n<none>:<none> sha256:bbb\n' ;;
      inspect) printf '[{"Id":"sha256:ccc","Config":{"Labels":{"io.agentruntime.cli.auto":"true"}}}]' ;;
      rm) ;;
    esac ;;
  ps) printf 'c1 agentruntime-agent-codex:2.6.3\nc2 sha256:ddd\n' ;;
  inspect) printf 'sha256:eee\nsha256:ddd\n' ;;
esac
`, dir)
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return DockerCLI{Command: path}, dir
}

func TestDockerCLIBuildsOverlayFromStdin(t *testing.T) {
	docker, dir := fakeDockerCLI(t)
	build := Build{Provider: ProviderCodex, Base: BaseImage{Ref: "agentruntime-agent-codex:2.6.3"}, Tag: "agentruntime-agent-codex:2.6.3-cx0.175.0"}
	err := docker.Build(context.Background(), build, map[string]string{LabelAuto: "true", LabelBaseID: "sha256:base"}, []string{"@openai/codex@0.175.0"})
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, _ := os.ReadFile(filepath.Join(dir, "dockerfile"))
	if string(dockerfile) != OverlayDockerfile("agentruntime-agent-codex:2.6.3", []string{"@openai/codex@0.175.0"}) ||
		!strings.Contains(string(dockerfile), "USER root") || !strings.HasSuffix(string(dockerfile), "USER agent\n") {
		t.Fatalf("Dockerfile:\n%s", dockerfile)
	}
	commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
	want := "build --pull=false -t agentruntime-agent-codex:2.6.3-cx0.175.0 --label io.agentruntime.cli.auto=true --label io.agentruntime.cli.base-id=sha256:base -"
	if strings.TrimSpace(string(commands)) != want {
		t.Fatalf("command = %s", commands)
	}
	for _, bad := range []string{"@openai/codex@latest", "@openai/codex@1.0.0;rm -rf /", "codex"} {
		if err := docker.Build(context.Background(), build, nil, []string{bad}); err == nil {
			t.Fatalf("package %q accepted", bad)
		}
	}
}

func TestDockerCLISmokeTestRunsWithoutNetwork(t *testing.T) {
	docker, dir := fakeDockerCLI(t)
	version, err := docker.CLIVersion(context.Background(), "agentruntime-agent-codex:2.6.3-cx0.175.0", "codex")
	if err != nil || version != "0.175.0" {
		t.Fatalf("version = %q, %v", version, err)
	}
	commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
	command := strings.TrimSpace(string(commands))
	if !strings.HasPrefix(command, "run --rm --pull never --network none --name agentd-cli-smoke-") || !strings.HasSuffix(command, " --entrypoint codex agentruntime-agent-codex:2.6.3-cx0.175.0 --version") {
		t.Fatalf("command = %s", commands)
	}
}

func TestDockerCLIListsOverlaysAndContainerImages(t *testing.T) {
	docker, _ := fakeDockerCLI(t)
	overlays, err := docker.ListAuto(context.Background())
	if err != nil || len(overlays) != 1 || overlays[0].Ref != "agentruntime-agent-codex:2.6.3-cx0.175.0" || overlays[0].ID != "sha256:aaa" {
		t.Fatalf("overlays = %+v, %v", overlays, err)
	}
	used, err := docker.ContainerImages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"agentruntime-agent-codex:2.6.3", "sha256:ddd", "sha256:eee"} {
		if !used[ref] {
			t.Fatalf("%s missing from %v", ref, used)
		}
	}
	info, err := docker.Inspect(context.Background(), "x:1")
	if err != nil || info.ID != "sha256:ccc" || info.Labels[LabelAuto] != "true" {
		t.Fatalf("inspect = %+v, %v", info, err)
	}
}
