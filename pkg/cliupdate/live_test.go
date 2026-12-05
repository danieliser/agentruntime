package cliupdate

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLiveUpdateAgainstDockerAndNPM exercises the real Docker CLI and npm
// registry. It builds a throwaway base with an older Codex from
// AGENTD_CLI_UPDATE_LIVE_BASE (a local codex image, for example
// agentruntime-agent-codex:2.6.2), then expects one update cycle to build,
// smoke-test and select an overlay with the registry's latest Codex, and a
// second cycle after the swap back to prune it. Opt in with
// AGENTD_CLI_UPDATE_LIVE=1.
func TestLiveUpdateAgainstDockerAndNPM(t *testing.T) {
	if os.Getenv("AGENTD_CLI_UPDATE_LIVE") != "1" {
		t.Skip("set AGENTD_CLI_UPDATE_LIVE=1 to run against Docker and npm")
	}
	source := os.Getenv("AGENTD_CLI_UPDATE_LIVE_BASE")
	if source == "" {
		t.Fatal("AGENTD_CLI_UPDATE_LIVE_BASE must name a local codex image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	const base = "agentruntime-cli-update-live:old"
	dockerfile := OverlayDockerfile(source, []string{"@openai/codex@0.173.0"})
	build := exec.CommandContext(ctx, "docker", "build", "-q", "-t", base, "-")
	build.Stdin = strings.NewReader(dockerfile)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build old base: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", base).Run() })

	docker := DockerCLI{}
	target := &fakeTarget{base: map[string]string{ProviderCodex: base}, images: map[string]string{ProviderCodex: base}}
	u := New(target, docker, NPMRegistry{}, Options{AutoUpdate: true, DataDir: t.TempDir(), Logf: t.Logf, PruneGrace: -1})
	if err := u.Check(ctx); err != nil {
		t.Fatal(err)
	}
	latest, err := NPMRegistry{}.Latest(ctx, Registry()[1])
	if err != nil {
		t.Fatal(err)
	}
	overlay := target.ProviderImages()[ProviderCodex]
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", overlay).Run() })
	if overlay != base+"-cx"+latest {
		t.Fatalf("new sessions use %s, want %s-cx%s", overlay, base, latest)
	}
	if version, err := docker.CLIVersion(ctx, overlay, "codex"); err != nil || version != latest {
		t.Fatalf("overlay codex = %q, %v", version, err)
	}
	info, err := docker.Inspect(ctx, overlay)
	if err != nil || info.Labels[LabelAuto] != "true" || info.Labels[LabelInstalled] != "codex" || info.Labels[labelVersion+"codex"] != latest {
		t.Fatalf("overlay labels = %v, %v", info.Labels, err)
	}
	if status := u.Status(); status.CLIs[1].InUse[ProviderCodex] != latest || status.CLIs[1].Release[ProviderCodex] != "0.173.0" {
		t.Fatalf("status = %+v", status.CLIs[1])
	}

	// Pinning codex returns new sessions to the base and prunes the overlay.
	pinned := New(target, docker, NPMRegistry{}, Options{AutoUpdate: true, DataDir: t.TempDir(), Pinned: map[string]bool{"codex": true}, Logf: t.Logf, PruneGrace: -1})
	if err := pinned.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if got := target.ProviderImages()[ProviderCodex]; got != base {
		t.Fatalf("pinned sessions use %s", got)
	}
	if _, err := docker.Inspect(ctx, overlay); err == nil {
		t.Fatalf("unused overlay %s was not pruned", overlay)
	}
}
