package main

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/cliupdate"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

func TestCLIUpdatesDefaultToAutoUpdateEverySixHours(t *testing.T) {
	t.Setenv("AGENTD_CLI_PIN", "")
	t.Setenv("AGENTD_CLI_AUTO_UPDATE", "")
	t.Setenv("AGENTD_CLI_UPDATE_INTERVAL", "")
	opts, err := configuredCLIUpdates(true, "", cliupdate.DefaultInterval)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.AutoUpdate || opts.Interval != 6*time.Hour || len(opts.Pinned) != 0 {
		t.Fatalf("defaults = %+v", opts)
	}
}

func TestCLIUpdatePinsFromFlagsAndEnvironment(t *testing.T) {
	t.Setenv("AGENTD_CLI_PIN", "")
	t.Setenv("AGENTD_CLI_AUTO_UPDATE", "")
	t.Setenv("AGENTD_CLI_UPDATE_INTERVAL", "")
	opts, err := configuredCLIUpdates(true, "claude", time.Hour)
	if err != nil || !opts.AutoUpdate || !reflect.DeepEqual(opts.Pinned, map[string]bool{"claude-code": true}) {
		t.Fatalf("per-CLI pin = %+v, %v", opts, err)
	}
	if opts, err = configuredCLIUpdates(true, "all", time.Hour); err != nil || opts.AutoUpdate {
		t.Fatalf("pin all left auto-update on: %+v, %v", opts, err)
	}
	if opts, err = configuredCLIUpdates(false, "", time.Hour); err != nil || opts.AutoUpdate {
		t.Fatalf("--cli-auto-update=false ignored: %+v, %v", opts, err)
	}

	t.Setenv("AGENTD_CLI_PIN", "")
	if opts, err = configuredCLIUpdates(true, "all", time.Hour); err != nil || opts.AutoUpdate {
		t.Fatalf("empty AGENTD_CLI_PIN cleared --cli-pin=all: %+v, %v", opts, err)
	}
	t.Setenv("AGENTD_CLI_PIN", "none")
	if opts, err = configuredCLIUpdates(true, "all", time.Hour); err != nil || !opts.AutoUpdate {
		t.Fatalf("AGENTD_CLI_PIN=none did not clear the flag pin: %+v, %v", opts, err)
	}
	t.Setenv("AGENTD_CLI_PIN", "codex")
	t.Setenv("AGENTD_CLI_UPDATE_INTERVAL", "12h")
	if opts, err = configuredCLIUpdates(true, "claude", time.Hour); err != nil || !reflect.DeepEqual(opts.Pinned, map[string]bool{"codex": true}) || opts.Interval != 12*time.Hour {
		t.Fatalf("environment override = %+v, %v", opts, err)
	}
	t.Setenv("AGENTD_CLI_AUTO_UPDATE", "false")
	if opts, err = configuredCLIUpdates(true, "", time.Hour); err != nil || opts.AutoUpdate {
		t.Fatalf("AGENTD_CLI_AUTO_UPDATE=false ignored: %+v, %v", opts, err)
	}
}

func TestCLIUpdateConfigurationRejectsBadValues(t *testing.T) {
	t.Setenv("AGENTD_CLI_PIN", "")
	t.Setenv("AGENTD_CLI_AUTO_UPDATE", "")
	t.Setenv("AGENTD_CLI_UPDATE_INTERVAL", "")
	if _, err := configuredCLIUpdates(true, "vim", time.Hour); err == nil {
		t.Fatal("unknown CLI pin accepted")
	}
	if _, err := configuredCLIUpdates(true, "", time.Minute); err == nil {
		t.Fatal("interval below the minimum accepted")
	}
	t.Setenv("AGENTD_CLI_AUTO_UPDATE", "sometimes")
	if _, err := configuredCLIUpdates(true, "", time.Hour); err == nil {
		t.Fatal("non-boolean AGENTD_CLI_AUTO_UPDATE accepted")
	}
}

type fakeSessionImages struct {
	sessions    []durable.Session
	generations map[string][]durable.Generation
}

func (f fakeSessionImages) ListSessions(context.Context) ([]durable.Session, error) {
	return f.sessions, nil
}

func (f fakeSessionImages) ListGenerations(_ context.Context, id string) ([]durable.Generation, error) {
	return f.generations[id], nil
}

func TestUnfinishedSessionImagesSkipFinishedSessions(t *testing.T) {
	store := fakeSessionImages{
		sessions: []durable.Session{{ID: "live", State: durable.StateRunning}, {ID: "done", State: durable.StateCompleted}},
		generations: map[string][]durable.Generation{
			"live": {{ImageReference: "agent-claude:2.6.3-cc2.1.340"}},
			"done": {{ImageReference: "agent-claude:2.6.3-cc2.1.338"}},
		},
	}
	refs, err := unfinishedSessionImages(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(refs, map[string]bool{"agent-claude:2.6.3-cc2.1.340": true}) {
		t.Fatalf("refs = %v", refs)
	}
}

func TestCLIUpdatesNeedADockerRuntime(t *testing.T) {
	updater := startCLIUpdates(context.Background(), map[string]runtime.Runtime{"local": runtime.NewLocalRuntime()}, "", t.TempDir(), nil, cliupdate.Options{})
	if updater != nil || cliUpdateStatus(updater) != nil {
		t.Fatal("updater started without a Docker runtime")
	}
}
