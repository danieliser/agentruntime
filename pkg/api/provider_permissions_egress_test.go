package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/danieliser/agentruntime/pkg/agent"
	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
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
		"uppercase":          {"GitHub.com"},
		"scheme":             {"https://github.com"},
		"port":               {"github.com:443"},
		"wildcard":           {"*.github.com"},
		"leading dot":        {".github.com"},
		"ipv4 literal":       {"10.0.0.1"},
		"ipv6 literal":       {"::1"},
		"underscore":         {"a_b.example.com"},
		"leading hyphen":     {"-a.example.com"},
		"path":               {"github.com/path"},
		"empty":              {""},
		"duplicate":          {"github.com", "github.com"},
		"duplicate mixed":    {"github.com", "api.github.com", "github.com"},
		"localhost":          {"localhost"},
		"loopback subdomain": {"app.localhost"},
		"mdns":               {"printer.local"},
		"docker host alias":  {"host.docker.internal"},
		"host gateway":       {"host-gateway"},
		"cloud metadata":     {"metadata.google.internal"},
		"internal namespace": {"svc.internal"},
		"reverse lookup":     {"1.0.0.127.in-addr.arpa"},
		"inet_aton two part": {"127.1"},
		"inet_aton hex":      {"0x7f000001"},
		"inet_aton hex lan":  {"0xa9fea9fe"},
		"inet_aton decimal":  {"2852039166"},
		"numeric top level":  {"a.123"},
		"trailing dot":       {"github.com."},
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

// containerReleaseRuntime records terminal container releases without Docker.
type containerReleaseRuntime struct {
	runtime.Runtime
	released []string
}

func (r *containerReleaseRuntime) ReleaseContainer(_ context.Context, sessionID string) error {
	r.released = append(r.released, sessionID)
	return nil
}

// Terminal release must reach the runtime for every docker session, including
// provider egress grants that have no execution policy.
func TestTerminalReleaseReachesRuntimeForEgressGrants(t *testing.T) {
	grants := map[string]SessionRequest{
		"plain docker":     {Agent: "claude", Runtime: "docker"},
		"provider egress":  restrictedEgressRequest("claude", []string{"github.com"}, true),
		"execution policy": {Agent: "codex", Runtime: "docker", ExecutionPolicy: &ExecutionPolicy{Version: "2.1", Workspace: "ephemeral", WorkspaceRetention: "terminal_receipt"}},
	}
	for name, request := range grants {
		t.Run(name, func(t *testing.T) {
			manifest, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			rt := &containerReleaseRuntime{}
			server := &Server{runtimes: map[string]runtime.Runtime{"docker": rt}, runtime: rt}
			server.releaseTerminalContainer(durable.Session{ID: "terminal-session", Runtime: "docker", RequestManifest: manifest})
			if len(rt.released) != 1 || rt.released[0] != "terminal-session" {
				t.Fatalf("terminal release calls = %v, want [terminal-session]", rt.released)
			}
		})
	}
}

func TestProviderEgressViewReportsEffectiveContract(t *testing.T) {
	request := restrictedEgressRequest("claude", []string{"github.com"}, true)
	manifest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	view := providerEgressView(manifest, "")
	if view == nil {
		t.Fatal("provider egress grant reported no view")
	}
	if view.Source != "provider_permissions" || !reflect.DeepEqual(view.CallerHosts, []string{"github.com"}) ||
		!reflect.DeepEqual(view.EffectiveHosts, []string{"api.anthropic.com", "github.com"}) || !view.Diagnostics {
		t.Fatalf("provider egress view = %+v", view)
	}
	grant, ok, err := runtime.EgressGrantFor(&request)
	if err != nil || !ok || view.PolicyHash != grant.Hash || len(view.PolicyHash) != len("sha256:")+64 {
		t.Fatalf("view hash %q does not match spawn grant hash %q (ok=%v err=%v)", view.PolicyHash, grant.Hash, ok, err)
	}

	execRequest := SessionRequest{Agent: "codex", ExecutionPolicy: &ExecutionPolicy{Version: "2.1", EgressAllowlist: []string{"chatgpt.com"}, EgressDiagnostics: true}}
	manifest, err = json.Marshal(execRequest)
	if err != nil {
		t.Fatal(err)
	}
	view = providerEgressView(manifest, "sha256:stored")
	if view == nil || view.Source != "execution_policy" || view.PolicyHash != "sha256:stored" ||
		!reflect.DeepEqual(view.CallerHosts, []string{"chatgpt.com"}) || !reflect.DeepEqual(view.EffectiveHosts, []string{"chatgpt.com"}) || !view.Diagnostics {
		t.Fatalf("execution policy egress view = %+v", view)
	}

	manifest, err = json.Marshal(SessionRequest{Agent: "claude", Runtime: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	if view := providerEgressView(manifest, ""); view != nil {
		t.Fatalf("session without an egress grant reported %+v", view)
	}
}

func TestProviderEgressAllowlistCapsHostCount(t *testing.T) {
	hosts := func(count int) []string {
		out := make([]string, count)
		for index := range out {
			out[index] = fmt.Sprintf("h%02d.example.com", index)
		}
		return out
	}
	request := restrictedEgressRequest("claude", hosts(MaxProviderEgressAllowlistHosts), false)
	if err := validateProviderPermissions(&request, "docker"); err != nil {
		t.Fatalf("%d hosts rejected: %v", MaxProviderEgressAllowlistHosts, err)
	}
	request = restrictedEgressRequest("claude", hosts(MaxProviderEgressAllowlistHosts+1), false)
	err := validateProviderPermissions(&request, "docker")
	if err == nil || !strings.Contains(egressRejectionMessage(t, err), "at most 64 hosts") {
		t.Fatalf("%d hosts accepted or wrong rejection: %v", MaxProviderEgressAllowlistHosts+1, err)
	}
}

// The serialized session view must carry provider_egress for a restricted Docker
// grant, and omit it for a session without any egress grant.
func TestV1SessionViewWiresProviderEgress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = httptest.NewRequest(http.MethodGet, "/api/v1/sessions/egress-view", nil)

	request := restrictedEgressRequest("claude", []string{"github.com"}, true)
	request.Runtime = "docker"
	manifest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	stored := durable.Session{ID: "egress-view", Runtime: "docker", Agent: "claude", State: durable.StateRunning, RequestManifest: manifest}
	server := &Server{agents: agent.DefaultRegistry(), runtimes: map[string]runtime.Runtime{"docker": &containerReleaseRuntime{}}, durableStore: memory.New()}
	view := server.v1SessionView(ginContext, stored)
	if view.ProviderEgress == nil {
		t.Fatal("restricted Docker grant reported no provider_egress in the session view")
	}
	if view.ProviderEgress.Source != "provider_permissions" || !reflect.DeepEqual(view.ProviderEgress.CallerHosts, []string{"github.com"}) ||
		!reflect.DeepEqual(view.ProviderEgress.EffectiveHosts, []string{"api.anthropic.com", "github.com"}) ||
		!view.ProviderEgress.Diagnostics || view.ProviderEgress.PolicyHash == "" {
		t.Fatalf("provider_egress = %+v", view.ProviderEgress)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"provider_egress":{`) {
		t.Fatalf("serialized session view lacks provider_egress: %s", encoded)
	}

	plain := durable.Session{ID: "plain-view", Runtime: "docker", Agent: "claude", State: durable.StateRunning}
	plain.RequestManifest, err = json.Marshal(SessionRequest{Agent: "claude", Runtime: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(server.v1SessionView(ginContext, plain))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "provider_egress") {
		t.Fatalf("session without an egress grant serialized provider_egress: %s", encoded)
	}
}
