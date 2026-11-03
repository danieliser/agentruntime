package api

import (
	"fmt"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"path/filepath"
	"reflect"

	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/durable"
)

// MaxProviderEgressAllowlistHosts bounds caller-named egress hosts. Spawn
// preflights every effective host under one 60-second budget.
const MaxProviderEgressAllowlistHosts = 64

func validateProviderPermissions(request *SessionRequest, runtimeName string) error {
	if request.ProviderPermissions == nil {
		return nil
	}
	p := request.ProviderPermissions
	if err := validateProviderToolPolicy(request, runtimeName); err != nil {
		return err
	}
	reject := func(reason string) error {
		return durable.NewError(durable.CodeExecutionPolicyUnsupported, "provider_permissions", reason, nil)
	}
	if p.Mode != "restricted" && p.Mode != "unrestricted" {
		return reject("mode must be restricted or unrestricted")
	}
	if p.ApprovalPolicy != "never" && p.ApprovalPolicy != "on-request" {
		return reject("approval_policy must be never or on-request")
	}
	if request.Agent != "claude" && request.Agent != "codex" {
		return reject("provider permissions support only Claude and Codex")
	}
	if request.ExecutionPolicy != nil {
		return reject("provider_permissions cannot be combined with execution_policy")
	}
	if p.Tools != "" && (p.Tools != "file_only" || runtimeName != "local" || p.Mode != "restricted" || request.Agent != "claude") {
		return reject("provider_permissions.tools=file_only is supported only for restricted local Claude")
	}
	if len(p.EgressAllowlist) > 0 || p.EgressDiagnostics {
		if p.Mode == "unrestricted" {
			return reject("unrestricted mode does not accept egress_allowlist or egress_diagnostics")
		}
		if runtimeName != "docker" {
			return reject("egress_allowlist and egress_diagnostics require the Docker runtime")
		}
		if len(p.EgressAllowlist) == 0 {
			return reject("egress_diagnostics requires a non-empty egress_allowlist")
		}
		if len(p.EgressAllowlist) > MaxProviderEgressAllowlistHosts {
			return reject(fmt.Sprintf("egress_allowlist accepts at most %d hosts", MaxProviderEgressAllowlistHosts))
		}
		canonical, err := canonicalProviderEgressAllowlist(p.EgressAllowlist)
		if err != nil {
			return reject(err.Error())
		}
		p.EgressAllowlist = canonical
	}
	if p.Mode == "unrestricted" {
		if p.ApprovalPolicy != "never" {
			return reject("unrestricted mode requires approval_policy=never")
		}
		return nil
	}
	if runtimeName != "docker" && runtimeName != "local" {
		return reject("restricted coding requires Docker or local runtime")
	}
	if request.WorkDir == "" {
		return reject("restricted coding requires an explicit project work_dir")
	}
	if len(request.Mounts) > 0 || len(request.Volumes) > 0 {
		return reject("restricted coding allows only the work_dir host mount")
	}
	if runtimeName == "docker" && request.Container != nil && ((request.Container.Network != "" && request.Container.Network != "bridge") || len(request.Container.SecurityOpt) > 0) {
		return reject("restricted coding cannot override container network or security controls")
	}
	if request.Context != "" && request.Context != "clean" {
		return reject("restricted coding requires clean context")
	}
	if request.Lifecycle != nil || request.Team != nil {
		return reject("restricted coding does not grant lifecycle hooks or teams")
	}
	if request.Claude != nil && (len(request.Claude.SettingsJSON) > 0 || request.Claude.MemoryPath != "" || request.Claude.Bare) {
		return reject("restricted coding does not accept Claude settings, memory or bare-mode overrides")
	}
	if request.Codex != nil && (len(request.Codex.ConfigTOML) > 0 || request.Codex.ApprovalMode != "") {
		return reject("restricted coding does not accept Codex config or approval overrides")
	}
	if runtimeName == "local" {
		if request.Agent == "claude" && (request.Skills != nil || request.Trace != nil) {
			return reject("restricted local Claude does not accept caller skills or trace configuration")
		}
		if err := runtime.CheckRestrictedLocalProviderPermissions(request.Agent, p.Tools); err != nil {
			if request.Agent == "codex" && p.Tools == "" {
				return reject("provider/version/platform has no qualified read-confined local sandbox")
			}
			return err
		}
		if !filepath.IsAbs(request.WorkDir) {
			return reject("restricted local coding requires an absolute project work_dir")
		}
		if (request.Agent != "claude" && request.Claude != nil) || (request.Agent == "claude" && (request.Codex != nil || (request.Claude != nil && !reflect.DeepEqual(*request.Claude, ClaudeConfig{})))) {
			return reject("restricted local coding does not accept caller provider configuration")
		}
		if len(request.MCPServers) > 0 {
			return reject("restricted local coding does not grant external MCP processes or servers")
		}
		for name := range request.Env {
			if !apischema.RestrictedLocalEnvAllowed(name) {
				return reject(fmt.Sprintf("environment variable %q is not supported for restricted local coding", name))
			}
		}
	}
	request.Runtime = runtimeName
	// Provider configuration is explicit. Discovery must not import owner config,
	// credentials, MCP servers, permissions or sibling mounts from the host.
	request.Context = "clean"
	request.AutoDiscover = false
	return nil
}

// canonicalProviderEgressAllowlist applies the execution-policy list rules
// (unique, non-empty) and the runtime's exact-host rule shared with spawn.
func canonicalProviderEgressAllowlist(hosts []string) ([]string, error) {
	canonical, err := canonicalUnique(hosts)
	if err != nil {
		return nil, fmt.Errorf("egress_allowlist must contain unique non-empty exact hosts")
	}
	for _, host := range canonical {
		if !runtime.CanonicalEgressHost(host) {
			return nil, fmt.Errorf("egress host %q is not a lowercase exact DNS host", host)
		}
	}
	return canonical, nil
}

// requestEgressDiagnostics reports whether a request opted into proxy
// diagnostics on whichever egress grant it carries.
func requestEgressDiagnostics(request *SessionRequest) bool {
	if request == nil {
		return false
	}
	if request.ExecutionPolicy != nil {
		return request.ExecutionPolicy.EgressDiagnostics
	}
	return request.ProviderPermissions != nil && request.ProviderPermissions.EgressDiagnostics
}
