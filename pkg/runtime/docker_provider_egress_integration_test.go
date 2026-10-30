package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
)

// TestDockerProviderPermissionsEgressAllowlistEnforcesHosts runs a restricted
// Docker coding grant with one extra allowlisted host against a real daemon.
// The allowlisted host must be reachable through the session proxy, an
// unlisted host must be denied, and diagnostics must attribute the denial.
// Terminal cleanup uses ReleaseContainer, the same call AgentD makes after a
// durable terminal receipt, and must leave no policy proxy or network behind
// while retaining the diagnostics file. Opt-in because it starts containers
// and makes public HTTPS requests.
func TestDockerProviderPermissionsEgressAllowlistEnforcesHosts(t *testing.T) {
	if os.Getenv("AGENTRUNTIME_DOCKER_INTEGRATION") != "1" {
		t.Skip("set AGENTRUNTIME_DOCKER_INTEGRATION=1 to run Docker egress tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI is unavailable")
	}
	image := os.Getenv("AGENTRUNTIME_DOCKER_POLICY_IMAGE")
	if image == "" {
		image = DefaultDockerImage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	for _, requiredImage := range []string{image, defaultDockerProxyImage} {
		if _, err := dockerOutput(ctx, "image", "inspect", requiredImage); err != nil {
			t.Skipf("Docker image %q is unavailable: %v", requiredImage, err)
		}
	}

	diagnosticDir := t.TempDir()
	runtime := NewDockerRuntime(DockerConfig{Image: image, DataDir: t.TempDir(), DiagnosticDir: diagnosticDir})
	sessionID := uuid.NewString()
	t.Cleanup(func() {
		// Release only this session's objects; Cleanup("") would sweep every
		// policy network on the daemon, including live sessions.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_ = runtime.ReleaseContainer(cleanupCtx, sessionID)
	})

	const probe = `set -u
status="$(curl --connect-timeout 10 --max-time 20 -sS -o /dev/null -w '%{http_code}' https://github.com/ 2>/dev/null)"
if [ "$status" = "000" ] || [ -z "$status" ]; then
  exit 61
fi
if curl --connect-timeout 5 --max-time 10 -sS -o /dev/null https://example.com/ >/dev/null 2>&1; then
  exit 62
fi
if env -u HTTP_PROXY -u HTTPS_PROXY -u http_proxy -u https_proxy -u ALL_PROXY -u all_proxy -u NO_PROXY -u no_proxy curl --noproxy '*' --connect-timeout 3 --max-time 5 -sS -o /dev/null https://1.1.1.1/ >/dev/null 2>&1; then
  exit 63
fi
printf '%s\n' 'provider-egress-probe-ok'`
	request := &apischema.SessionRequest{Agent: "claude", Context: "clean", AutoDiscover: false,
		ProviderPermissions: &apischema.ProviderPermissions{
			Mode: "restricted", ApprovalPolicy: "on-request",
			EgressAllowlist: []string{"github.com"}, EgressDiagnostics: true,
		},
	}
	spawn := SpawnConfig{
		SessionID: sessionID, Generation: 1, IdempotencyKey: "provider-egress-" + sessionID,
		RequestHash: "sha256:provider-egress", AgentName: "claude",
		Cmd: []string{"sh", "-c", probe}, Request: request,
	}
	handle, err := runtime.Spawn(ctx, spawn)
	if err != nil {
		t.Fatalf("spawn restricted provider session: %v", err)
	}
	stdout := make(chan []byte, 1)
	go func() {
		bytes, _ := io.ReadAll(handle.Stdout())
		stdout <- bytes
	}()
	result := <-handle.Wait()
	output := <-stdout
	if result.Err != nil || result.Code != 0 || !strings.Contains(string(output), "provider-egress-probe-ok") {
		t.Fatalf("provider egress probe output=%q exit=%+v", output, result)
	}
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer inspectCancel()
	var egressErr *EgressError
	if err := runtime.InspectEgressFailure(inspectCtx, spawn); !errors.As(err, &egressErr) || egressErr.Code != EgressDenied || egressErr.Host != "example.com" {
		t.Fatalf("diagnostics did not attribute the unlisted host: %v", err)
	}

	// Production terminal cleanup: the proxy and network must be gone afterwards.
	if err := runtime.ReleaseContainer(inspectCtx, sessionID); err != nil {
		t.Fatalf("terminal release: %v", err)
	}
	filter := "label=" + policySessionLabelKey + "=" + sessionID
	for _, check := range [][]string{{"ps", "-aq", "--filter", filter}, {"network", "ls", "-q", "--filter", filter}} {
		remaining, err := dockerOutput(inspectCtx, check...)
		if err != nil {
			t.Fatalf("docker %s: %v", strings.Join(check, " "), err)
		}
		if strings.TrimSpace(remaining) != "" {
			t.Fatalf("terminal release left policy objects behind for %v: %q", check, remaining)
		}
	}
	diagnostics, err := os.ReadFile(filepath.Join(diagnosticDir, sessionID+".egress.ndjson"))
	if err != nil {
		t.Fatalf("terminal release did not retain diagnostics: %v", err)
	}
	for _, host := range []string{"github.com", "example.com"} {
		if !strings.Contains(string(diagnostics), `"connect_host":"`+host+`"`) {
			t.Fatalf("diagnostics missing CONNECT host %s: %s", host, diagnostics)
		}
	}
}
