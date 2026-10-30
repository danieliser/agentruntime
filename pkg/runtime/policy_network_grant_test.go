package runtime

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
)

func providerEgressRequest(agent string, allowlist []string, diagnostics bool) *apischema.SessionRequest {
	return &apischema.SessionRequest{Agent: agent, ProviderPermissions: &apischema.ProviderPermissions{
		Mode: "restricted", ApprovalPolicy: "on-request", EgressAllowlist: allowlist, EgressDiagnostics: diagnostics,
	}}
}

func TestPolicyNetworkSpecSourcesProviderGrantWithAgentEndpoints(t *testing.T) {
	tests := []struct {
		name      string
		agent     string
		allowlist []string
		want      []string
	}{
		{"claude adds api endpoint", "claude", []string{"registry.npmjs.org", "github.com"}, []string{"api.anthropic.com", "github.com", "registry.npmjs.org"}},
		{"codex adds auth and chatgpt endpoints", "codex", []string{"github.com"}, []string{"auth.openai.com", "chatgpt.com", "github.com"}},
		{"caller naming an endpoint is deduplicated", "claude", []string{"api.anthropic.com", "github.com"}, []string{"api.anthropic.com", "github.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := policyNetworkSpec(SpawnConfig{SessionID: "session-provider-grant", Request: providerEgressRequest(tt.agent, tt.allowlist, true)})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spec.AllowedHosts, tt.want) {
				t.Fatalf("allowed hosts = %v, want %v", spec.AllowedHosts, tt.want)
			}
			if !spec.Diagnostics {
				t.Fatal("diagnostics opt-in lost from the provider grant")
			}
			if err := spec.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPolicyNetworkSpecProviderGrantHashCoversEffectiveAllowlist(t *testing.T) {
	first, err := policyNetworkSpec(SpawnConfig{SessionID: "session-hash", Request: providerEgressRequest("claude", []string{"github.com"}, false)})
	if err != nil {
		t.Fatal(err)
	}
	again, err := policyNetworkSpec(SpawnConfig{SessionID: "session-hash", Request: providerEgressRequest("claude", []string{"github.com"}, false)})
	if err != nil {
		t.Fatal(err)
	}
	if first.PolicyHash != again.PolicyHash || first.NetworkName() != again.NetworkName() {
		t.Fatalf("identical grants produced different networks: %s vs %s", first.PolicyHash, again.PolicyHash)
	}
	for name, request := range map[string]*apischema.SessionRequest{
		"different host":            providerEgressRequest("claude", []string{"gitlab.com"}, false),
		"diagnostics toggled":       providerEgressRequest("claude", []string{"github.com"}, true),
		"different agent endpoints": providerEgressRequest("codex", []string{"github.com"}, false),
	} {
		changed, err := policyNetworkSpec(SpawnConfig{SessionID: "session-hash", Request: request})
		if err != nil {
			t.Fatal(name, err)
		}
		if changed.PolicyHash == first.PolicyHash {
			t.Fatalf("%s did not change the policy hash", name)
		}
	}
}

func TestPolicyNetworkRequiredOnlyForAnEgressGrant(t *testing.T) {
	tests := []struct {
		name    string
		request *apischema.SessionRequest
		want    bool
	}{
		{"no request", nil, false},
		{"provider restricted without allowlist", providerEgressRequest("claude", nil, false), false},
		{"provider restricted with empty allowlist", providerEgressRequest("claude", []string{}, false), false},
		{"provider restricted with allowlist", providerEgressRequest("claude", []string{"github.com"}, false), true},
		{"execution policy keeps its network", &apischema.SessionRequest{ExecutionPolicy: &apischema.ExecutionPolicy{Version: "2.1"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PolicyNetworkRequired(tt.request); got != tt.want {
				t.Fatalf("PolicyNetworkRequired = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExecutionPolicyEgressDoesNotAddProviderEndpoints(t *testing.T) {
	spec, err := policyNetworkSpec(SpawnConfig{SessionID: "session-exec", Request: &apischema.SessionRequest{Agent: "codex", ExecutionPolicy: &apischema.ExecutionPolicy{
		Version: "2.1", EgressAllowlist: []string{"chatgpt.com"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"chatgpt.com"}; !reflect.DeepEqual(spec.AllowedHosts, want) {
		t.Fatalf("execution policy hosts = %v, want caller-listed %v", spec.AllowedHosts, want)
	}
}

func TestDockerProviderEgressGrantJoinsPolicyNetworkWithProxyOnly(t *testing.T) {
	rt := NewDockerRuntime(DockerConfig{Image: "ubuntu:22.04"})
	spec, err := rt.prepareRun(SpawnConfig{
		Cmd: []string{"echo", "ok"}, SessionID: "provider-egress-1234",
		Request: providerEgressRequest("claude", []string{"github.com"}, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer spec.cleanup()
	network := flagValue(spec.args, "--network")
	if !strings.HasPrefix(network, policyNetworkPrefix) || network == defaultDockerPolicyNetworkName {
		t.Fatalf("provider egress grant did not join its policy network: %v", spec.args)
	}
	envBytes, err := os.ReadFile(flagValue(spec.args, "--env-file"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(envBytes)
	if !strings.Contains(env, "HTTPS_PROXY=http://agentruntime-proxy:3128\n") {
		t.Fatalf("provider egress environment does not route through the policy proxy: %q", env)
	}
	if strings.Contains(env, "host.docker.internal") || strings.Contains(env, "host-gateway") {
		t.Fatalf("provider egress environment bypasses the policy proxy: %q", env)
	}
}

func TestDockerProviderPermissionsWithoutEgressKeepsDefaultNetwork(t *testing.T) {
	rt := NewDockerRuntime(DockerConfig{Image: "ubuntu:22.04"})
	spec, err := rt.prepareRun(SpawnConfig{
		Cmd: []string{"echo", "ok"}, SessionID: "provider-no-egress-1234",
		Request: providerEgressRequest("claude", nil, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer spec.cleanup()
	if network := flagValue(spec.args, "--network"); strings.HasPrefix(network, policyNetworkPrefix) {
		t.Fatalf("restricted coding without an allowlist joined a policy network: %v", spec.args)
	}
}

// A session that is released and then spawned again with the same ID must
// recreate its policy network and proxy. The ensure cache must not survive release.
func TestPolicyEnsureRecreatesNetworkAfterSessionRelease(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "docker.log")
	installFakeDocker(t, `#!/bin/sh
LOG='`+logPath+`'
echo "$*" >> "$LOG"
case "$1" in
  network)
    if [ "$2" = "inspect" ]; then exit 1; fi
    exit 0 ;;
  inspect)
    echo "Error: No such object: missing" >&2
    exit 1 ;;
  run)
    echo "stub-container-id"
    exit 0 ;;
esac
exit 0
`)
	manager := &NetworkManager{DataDir: t.TempDir()}
	spec := PolicyNetworkSpec{
		PolicyHash: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		SessionID:  "stale-session", AllowedHosts: []string{"api.anthropic.com"},
	}
	ctx := context.Background()
	if err := manager.EnsurePolicyProxy(ctx, spec); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if err := manager.ReleasePolicySession(ctx, spec.SessionID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := manager.EnsurePolicyProxy(ctx, spec); err != nil {
		t.Fatalf("ensure after release: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "network create --driver bridge --internal") && strings.Contains(line, spec.NetworkName()) {
			created++
		}
	}
	if created != 2 {
		t.Fatalf("policy network created %d times, want 2 (once before and once after release):\n%s", created, raw)
	}
}

// The grant alone selects the network. A caller's container network must never
// replace it, whether the caller asks for bridge or host.
func TestPrepareRunPolicyNetworkWinsOverContainerNetwork(t *testing.T) {
	for _, network := range []string{"bridge", "host"} {
		t.Run(network, func(t *testing.T) {
			request := providerEgressRequest("claude", []string{"github.com"}, false)
			request.Container = &apischema.ContainerConfig{Network: network}
			rt := NewDockerRuntime(DockerConfig{Image: "ubuntu:22.04"})
			spec, err := rt.prepareRun(SpawnConfig{
				Cmd: []string{"echo", "ok"}, SessionID: "container-network-1234", Request: request,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer spec.cleanup()
			var networks []string
			for index, arg := range spec.args {
				if arg == "--network" && index+1 < len(spec.args) {
					networks = append(networks, spec.args[index+1])
				}
			}
			if len(networks) != 1 || !strings.HasPrefix(networks[0], policyNetworkPrefix) {
				t.Fatalf("--network values = %v, want one policy network", networks)
			}
		})
	}
}

func TestCanonicalEgressHostAcceptsPublicNames(t *testing.T) {
	for _, host := range []string{"github.com", "registry.npmjs.org", "api.anthropic.com", "xn--mnchen-3ya.de", "a-b.example.co"} {
		if !CanonicalEgressHost(host) {
			t.Fatalf("%q rejected", host)
		}
	}
}

// The production terminal path calls ReleaseContainer for every docker session.
// It must also query policy objects by the session label, with or without an
// execution policy, or the proxy and network leak after completion.
func TestDockerReleaseContainerReleasesPolicyObjects(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "docker.log")
	installFakeDocker(t, `#!/bin/sh
LOG='`+logPath+`'
echo "$*" >> "$LOG"
exit 0
`)
	rt := NewDockerRuntime(DockerConfig{Image: "ubuntu:22.04", DataDir: t.TempDir()})
	const sessionID = "release-session-1234"
	if err := rt.ReleaseContainer(context.Background(), sessionID); err != nil {
		t.Fatalf("ReleaseContainer: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "network ls -q --filter label="+policySessionLabelKey+"="+sessionID) {
		t.Fatalf("terminal container release did not release policy objects:\n%s", raw)
	}
}

// An allowlisted name that resolves to a private address must not tunnel. The
// private-destination deny has to precede every allow rule for that to hold.
func TestRenderPolicyProxyConfigDeniesPrivateDestinationsBeforeAllow(t *testing.T) {
	config, err := RenderPolicyProxyConfig([]string{"github.com"})
	if err != nil {
		t.Fatal(err)
	}
	deny := strings.Index(config, "http_access deny CONNECT private_dst")
	allow := strings.Index(config, "http_access allow CONNECT allowed_host_0")
	if deny < 0 || allow < 0 || deny > allow {
		t.Fatalf("private destination deny (%d) must precede allow (%d):\n%s", deny, allow, config)
	}
	for _, network := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "127.0.0.0/8", "fc00::/7"} {
		if !strings.Contains(config, "acl private_dst dst ") || !strings.Contains(config, network) {
			t.Fatalf("private destination ACL lacks %s:\n%s", network, config)
		}
	}
}

// Squid writes a tunnel record when the tunnel closes, which can trail the agent's
// exit. Log reads must settle across two reads before the records are returned.
func TestPolicyProxyLogsSettlesBeforeReturningRecords(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "reads")
	installFakeDocker(t, `#!/bin/sh
COUNT='`+counter+`'
n=$(cat "$COUNT" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "$COUNT"
printf '%b\n' '1787221724.812\tchatgpt.com'
if [ "$n" -gt 1 ]; then printf '%b\n' '1787221725.001\tauth.openai.com'; fi
`)
	manager := &NetworkManager{}
	logs, err := manager.policyProxyLogs(context.Background(), "proxy-settle")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "chatgpt.com") || !strings.Contains(logs, "auth.openai.com") {
		t.Fatalf("log read returned before records settled: %q", logs)
	}
}
