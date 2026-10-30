package runtime

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestDockerPolicyProxyDeniesPrivateAliasDestination puts a service on the policy
// network under a public-looking alias, so the name resolves to a private address.
// The policy proxy must refuse the CONNECT even though the name is allowlisted.
// Opt-in because it starts containers.
func TestDockerPolicyProxyDeniesPrivateAliasDestination(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, requiredImage := range []string{image, defaultDockerProxyImage} {
		if _, err := dockerOutput(ctx, "image", "inspect", requiredImage); err != nil {
			t.Skipf("Docker image %q is unavailable: %v", requiredImage, err)
		}
	}

	const alias = "private-alias.example.org"
	sessionID := uuid.NewString()
	runtime := NewDockerRuntime(DockerConfig{Image: image, DataDir: t.TempDir()})
	manager := runtime.manager()
	spec := PolicyNetworkSpec{
		PolicyHash: "sha256:" + strings.Repeat("a", 64),
		SessionID:  sessionID, AllowedHosts: []string{alias},
	}
	target := "agentruntime-alias-" + sessionID[:8]
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_, _ = dockerOutput(cleanupCtx, "rm", "-f", target)
		_ = runtime.ReleaseContainer(cleanupCtx, sessionID)
	})

	if err := manager.EnsurePolicyProxy(ctx, spec); err != nil {
		t.Fatalf("ensure policy proxy: %v", err)
	}
	if _, err := dockerOutput(ctx, "run", "-d", "--name", target, "--network", spec.NetworkName(),
		"--network-alias", alias, image, "sleep", "120"); err != nil {
		t.Fatalf("start alias target: %v", err)
	}
	probe := "curl -sS -o /dev/null --max-time 10 --proxy " + manager.proxyURL() + " https://" + alias + "/ 2>&1; echo rc=$?"
	output, err := dockerOutput(ctx, "run", "--rm", "--network", spec.NetworkName(),
		"--entrypoint", "sh", image, "-c", probe)
	if err != nil {
		t.Fatalf("probe through policy proxy: %v", err)
	}
	if !strings.Contains(output, "response 403") {
		t.Fatalf("policy proxy tunneled an allowlisted name that resolves to a private address: %s", output)
	}
}
