package api

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

func restrictedEgressRequest(agent string, allowlist []string, diagnostics bool) SessionRequest {
	return SessionRequest{Agent: agent, Runtime: "docker", WorkDir: "/tmp/project", ProviderPermissions: &ProviderPermissions{
		Mode: "restricted", ApprovalPolicy: "on-request", EgressAllowlist: allowlist, EgressDiagnostics: diagnostics,
	}}
}

func egressRejectionMessage(t *testing.T, err error) string {
	t.Helper()
	var durableErr *durable.Error
	if !errors.As(err, &durableErr) || durableErr.Code != durable.CodeExecutionPolicyUnsupported {
		t.Fatalf("error = %v, want %s", err, durable.CodeExecutionPolicyUnsupported)
	}
	return durableErr.Message
}

func TestProviderPermissionsEgressAllowlistCanonicalizesExactHosts(t *testing.T) {
	request := restrictedEgressRequest("claude", []string{"registry.npmjs.org", "github.com"}, true)
	if err := validateProviderPermissions(&request, "docker"); err != nil {
		t.Fatal(err)
	}
	if got, want := request.ProviderPermissions.EgressAllowlist, []string{"github.com", "registry.npmjs.org"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("canonical allowlist = %v, want %v", got, want)
	}
}

func TestProviderPermissionsEgressAllowlistRejectsNonCanonicalHosts(t *testing.T) {
	for name, allowlist := range map[string][]string{
		"uppercase":       {"GitHub.com"},
		"scheme":          {"https://github.com"},
		"port":            {"github.com:443"},
		"wildcard":        {"*.github.com"},
		"leading dot":     {".github.com"},
		"ipv4 literal":    {"10.0.0.1"},
		"ipv6 literal":    {"::1"},
		"underscore":      {"a_b.example.com"},
		"leading hyphen":  {"-a.example.com"},
		"path":            {"github.com/path"},
		"empty":           {""},
		"duplicate":       {"github.com", "github.com"},
		"duplicate mixed": {"github.com", "api.github.com", "github.com"},
	} {
		t.Run(name, func(t *testing.T) {
			request := restrictedEgressRequest("claude", allowlist, false)
			err := validateProviderPermissions(&request, "docker")
			if err == nil {
				t.Fatalf("allowlist %q accepted", allowlist)
			}
			egressRejectionMessage(t, err)
		})
	}
}

func TestProviderPermissionsEgressRejectsUnrestrictedNonDockerAndOrphanDiagnostics(t *testing.T) {
	tests := []struct {
		name, runtime, wantMessage string
		request                    SessionRequest
	}{
		{"unrestricted with allowlist", "docker", "unrestricted mode does not accept",
			SessionRequest{Agent: "claude", Runtime: "docker", WorkDir: "/tmp/project", ProviderPermissions: &ProviderPermissions{Mode: "unrestricted", ApprovalPolicy: "never", EgressAllowlist: []string{"github.com"}}}},
		{"unrestricted with diagnostics", "docker", "unrestricted mode does not accept",
			SessionRequest{Agent: "claude", Runtime: "docker", WorkDir: "/tmp/project", ProviderPermissions: &ProviderPermissions{Mode: "unrestricted", ApprovalPolicy: "never", EgressDiagnostics: true}}},
		{"restricted local with allowlist", "local", "require the Docker runtime",
			SessionRequest{Agent: "claude", Runtime: "local", WorkDir: "/tmp/project", ProviderPermissions: &ProviderPermissions{Mode: "restricted", ApprovalPolicy: "on-request", EgressAllowlist: []string{"github.com"}}}},
		{"diagnostics without allowlist", "docker", "requires a non-empty egress_allowlist",
			restrictedEgressRequest("codex", nil, true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := tt.request
			err := validateProviderPermissions(&request, tt.runtime)
			if err == nil {
				t.Fatal("unexpected egress grant accepted")
			}
			if message := egressRejectionMessage(t, err); !strings.Contains(message, tt.wantMessage) {
				t.Fatalf("rejection %q does not contain %q", message, tt.wantMessage)
			}
		})
	}
}

func TestProviderPermissionsEgressDiagnosticsWithAllowlistIsAccepted(t *testing.T) {
	request := restrictedEgressRequest("codex", []string{"github.com"}, true)
	if err := validateProviderPermissions(&request, "docker"); err != nil {
		t.Fatal(err)
	}
	if !requestEgressDiagnostics(&request) {
		t.Fatal("diagnostics opt-in not visible to the egress inspector")
	}
}

func TestProviderPermissionsEgressAbsentOrEmptyLeavesBehaviorUnchanged(t *testing.T) {
	for name, allowlist := range map[string][]string{"omitted": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			request := restrictedEgressRequest("claude", allowlist, false)
			if err := validateProviderPermissions(&request, "docker"); err != nil {
				t.Fatal(err)
			}
			if requestEgressDiagnostics(&request) {
				t.Fatal("absent egress grant reported diagnostics")
			}
			if !reflect.DeepEqual(request.ProviderPermissions.EgressAllowlist, allowlist) {
				t.Fatalf("allowlist mutated: %v", request.ProviderPermissions.EgressAllowlist)
			}
		})
	}
	encoded, err := json.Marshal(ProviderPermissions{Mode: "restricted", ApprovalPolicy: "on-request"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "egress_") {
		t.Fatalf("absent egress grant serialized: %s", encoded)
	}
}

func TestRequestEgressDiagnosticsReadsEitherGrant(t *testing.T) {
	if !requestEgressDiagnostics(&SessionRequest{ExecutionPolicy: &ExecutionPolicy{EgressDiagnostics: true}}) {
		t.Fatal("execution policy diagnostics not detected")
	}
	if !requestEgressDiagnostics(&SessionRequest{ProviderPermissions: &ProviderPermissions{EgressAllowlist: []string{"github.com"}, EgressDiagnostics: true}}) {
		t.Fatal("provider permission diagnostics not detected")
	}
	if requestEgressDiagnostics(nil) || requestEgressDiagnostics(&SessionRequest{ProviderPermissions: &ProviderPermissions{Mode: "restricted"}}) {
		t.Fatal("request without diagnostics reported an opt-in")
	}
}

// egressInspectorFake records whether bootstrap-failure attribution consulted
// the runtime, without starting any container.
type egressInspectorFake struct {
	runtime.Runtime
	calls int
}

func (f *egressInspectorFake) InspectEgressFailure(context.Context, runtime.SpawnConfig) error {
	f.calls++
	return nil
}

func TestEgressDiagnosticsAttributionFollowsEitherGrant(t *testing.T) {
	tests := []struct {
		name    string
		request SessionRequest
		want    int
	}{
		{"provider diagnostics", restrictedEgressRequest("claude", []string{"github.com"}, true), 1},
		{"provider without diagnostics", restrictedEgressRequest("claude", []string{"github.com"}, false), 0},
		{"execution policy diagnostics", SessionRequest{ExecutionPolicy: &apischema.ExecutionPolicy{EgressDiagnostics: true}}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &egressInspectorFake{}
			request := tt.request
			_ = inspectNativeEgressFailure(fake, runtime.SpawnConfig{Request: &request})
			if fake.calls != tt.want {
				t.Fatalf("InspectEgressFailure calls = %d, want %d", fake.calls, tt.want)
			}
		})
	}
}
