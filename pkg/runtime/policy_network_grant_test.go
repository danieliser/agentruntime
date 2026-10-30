package runtime

import (
	"os"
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
