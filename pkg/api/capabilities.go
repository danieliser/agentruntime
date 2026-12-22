package api

import (
	"net/http"

	"sort"

	"github.com/gin-gonic/gin"

	"github.com/danieliser/agentruntime/pkg/agent"
	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/cliupdate"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/modelcatalog"
	"github.com/danieliser/agentruntime/pkg/observer"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/skills"
)

type replayCapabilities struct {
	SequenceCursor     bool `json:"sequence_cursor"`
	StoredThenLive     bool `json:"stored_then_live"`
	RestartPersistence bool `json:"restart_persistence"`
}

const recoveryCapabilityVersion = "1.0"

type recoveryCapabilities struct {
	Version             string   `json:"version"`
	DaemonRestart       string   `json:"daemon_restart"`
	SupportedRuntimes   []string `json:"supported_runtimes"`
	UnsupportedRuntimes []string `json:"unsupported_runtimes"`
}

type authenticationCapabilities struct {
	Mode               string `json:"mode"`
	Transport          string `json:"transport"` // Deprecated: use HTTPTransport.
	HTTPTransport      string `json:"http_transport"`
	WebSocketTransport string `json:"websocket_transport"`
}

type structuredOutputCapabilities struct {
	Providers       []string `json:"providers"`
	NativeEnforced  bool     `json:"native_enforced"`
	SchemaHash      string   `json:"schema_hash"`
	DefaultMaxBytes int      `json:"default_max_bytes"`
	MaximumBytes    int      `json:"maximum_bytes"`
	ResultEvent     string   `json:"result_event"`
	ResultEndpoint  string   `json:"result_endpoint"`
}

type workspaceProfileCapabilities struct {
	Name               string   `json:"name"`
	Retention          string   `json:"retention"`
	Filesystems        []string `json:"filesystems"`
	Network            string   `json:"network"`
	HostMounts         bool     `json:"host_mounts"`
	AmbientCredentials bool     `json:"ambient_credentials"`
}

type credentialGrantCapabilities struct {
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	RequestEnv      string `json:"request_env"`
	Materialization string `json:"materialization"`
	Persistence     string `json:"persistence"`
}

type egressPolicyCapabilities struct {
	PolicyField            string              `json:"policy_field"`
	PolicyFields           []string            `json:"policy_fields"`
	DiagnosticPolicyField  string              `json:"diagnostic_policy_field"`
	DiagnosticPolicyFields []string            `json:"diagnostic_policy_fields"`
	DiagnosticsDefault     bool                `json:"diagnostics_default"`
	DiagnosticRecordFields []string            `json:"diagnostic_record_fields"`
	DefaultDeny            bool                `json:"default_deny"`
	ExactHostsOnly         bool                `json:"exact_hosts_only"`
	ProxyRequired          bool                `json:"proxy_required"`
	DirectDNSIPEgress      bool                `json:"direct_dns_ip_egress"`
	EnvironmentProxyBypass bool                `json:"environment_proxy_bypass"`
	ProviderEndpoints      map[string][]string `json:"provider_endpoints"`
	ToolEndpoints          map[string][]string `json:"tool_endpoints"`
}

type resourceLimitCapabilities struct {
	PolicyField string         `json:"policy_field"`
	Defaults    ResourceLimits `json:"defaults"`
	Minimums    ResourceLimits `json:"minimums"`
	Maximums    ResourceLimits `json:"maximums"`
	BreachCode  string         `json:"breach_code"`
}

type containerLifecycleCapabilities struct {
	MaintainedDocker     bool   `json:"maintained_docker"`
	MaximumIdleTTL       string `json:"maximum_idle_ttl"`
	StoppedCleanup       bool   `json:"stopped_cleanup"`
	StoppedCleanupGrace  string `json:"stopped_cleanup_grace"`
	PortableResume       bool   `json:"portable_resume"`
	ResumeStateSchema    string `json:"resume_state_schema"`
	ResumeStateMediaType string `json:"resume_state_media_type"`
}

type skillCapabilities struct {
	SchemaVersions     []string          `json:"schema_versions"`
	Modes              []string          `json:"modes"`
	SupportedAgents    []string          `json:"supported_agents"`
	UnsupportedAgents  []string          `json:"unsupported_agents"`
	RuntimeEnforcement map[string]string `json:"runtime_enforcement"`
	BundleEndpoint     string            `json:"bundle_endpoint"`
	MaxArchiveBytes    int               `json:"max_archive_bytes"`
	MaxExpandedBytes   int               `json:"max_expanded_bytes"`
	MaxFiles           int               `json:"max_files"`
	MaxDepth           int               `json:"max_depth"`
	MaxEntries         int               `json:"max_entries"`
}

type providerPermissionCapabilities struct {
	ToolPolicyAgents               []string                              `json:"tool_policy_agents"`
	RestrictedLocalQualification   runtime.RestrictedLocalQualifications `json:"restricted_local_qualification"`
	Modes                          []string                              `json:"modes"`
	RestrictedRuntimes             []string                              `json:"restricted_runtimes"`
	RestrictedLocalAgents          []string                              `json:"restricted_local_agents"`
	RestrictedLocalFileToolsAgents []string                              `json:"restricted_local_file_tools_agents"`
	EgressAllowlist                bool                                  `json:"egress_allowlist"`
	EgressDiagnostics              bool                                  `json:"egress_diagnostics"`
}

// approvalCapabilities reports the approval clock and its lifecycle events.
type approvalCapabilities struct {
	RequestField   string   `json:"request_field"`
	DefaultTimeout string   `json:"default_timeout"`
	MinimumTimeout string   `json:"minimum_timeout"`
	MaximumTimeout string   `json:"maximum_timeout"`
	BoundedBy      string   `json:"bounded_by"`
	Events         []string `json:"events"`
	ExpiredCode    string   `json:"expired_code"`
	DecisionActor  bool     `json:"decision_actor"`
	// Questions is true when listed approvals include questions, marked by
	// kind "question" (answer them through the questions route).
	Questions bool `json:"questions"`
}

// sessionMediaCapabilities reports how media is stored and whether a request
// may set discard_media.
type sessionMediaCapabilities struct {
	Storage      string `json:"storage"` // "preserve" or "redact"
	DiscardMedia bool   `json:"discard_media"`
}

type v1Capabilities struct {
	AgentDVersion           string                         `json:"agentd_version"`
	CommitHash              string                         `json:"commit_hash"`
	APIVersions             []string                       `json:"api_versions"`
	EventSchemaVersions     []string                       `json:"event_schema_versions"`
	ProviderPermissions     providerPermissionCapabilities `json:"provider_permissions"`
	ExecutionPolicyVersions []string                       `json:"execution_policy_versions"`
	NativeProviders         []string                       `json:"native_providers"`
	Runtimes                []string                       `json:"runtimes"`
	LifecycleControls       []string                       `json:"lifecycle_controls"`
	Replay                  replayCapabilities             `json:"replay"`
	DockerReconstruction    bool                           `json:"docker_reconstruction"`
	Recovery                recoveryCapabilities           `json:"recovery"`
	PluginAPIVersions       []string                       `json:"plugin_api_versions"`
	Plugins                 []observer.PluginStatus        `json:"plugins"`
	ListenerScope           string                         `json:"listener_scope"`
	Authentication          authenticationCapabilities     `json:"authentication"`
	StructuredOutput        structuredOutputCapabilities   `json:"structured_output"`
	WorkspaceProfiles       []workspaceProfileCapabilities `json:"workspace_profiles"`
	CredentialGrants        []credentialGrantCapabilities  `json:"credential_grants"`
	EgressPolicy            egressPolicyCapabilities       `json:"egress_policy"`
	ResourceLimits          resourceLimitCapabilities      `json:"resource_limits"`
	ContainerLifecycle      containerLifecycleCapabilities `json:"container_lifecycle"`
	Skills                  skillCapabilities              `json:"skills"`
	SessionMedia            sessionMediaCapabilities       `json:"session_media"`
	Approvals               approvalCapabilities           `json:"approvals"`
	Questions               questionCapabilities           `json:"questions"`
	// Models is the default model catalog the dashboard offers per provider.
	Models map[string]modelcatalog.Provider `json:"models"`
	// CLIUpdates reports Docker image CLI versions, auto-update and pins.
	CLIUpdates *cliupdate.Status `json:"cli_updates,omitempty"`
}

func (s *Server) handleV1Capabilities(c *gin.Context) {
	runtimes := make([]string, 0, len(s.runtimes))
	dockerReconstruction := false
	portableResume := false
	stoppedCleanup := false
	for name := range s.runtimes {
		runtimes = append(runtimes, name)
		if name == "docker" {
			dockerReconstruction = true
			_, portableResume = s.runtimes[name].(runtime.PortableProviderState)
			_, stoppedCleanup = s.runtimes[name].(runtime.StoppedContainerPruner)
		}
	}
	restrictedRuntimes := []string{"docker"}
	restrictedLocalAgents := []string{}
	restrictedLocalFileToolsAgents := []string{}
	qualification := runtime.RestrictedLocalQualifications{
		RestrictedLocalQualification: runtime.RestrictedLocalQualification{Agent: "codex", State: "unqualified"},
		Agents:                       map[string]runtime.RestrictedLocalQualification{},
	}
	if _, available := s.runtimes["local"]; available {
		qualification = runtime.RestrictedLocalQualificationsStatus()
		for _, name := range []string{"codex", "claude"} {
			if !qualification.Agents[name].Qualified {
				continue
			}
			canonical := false
			switch s.agents.Get(name).(type) {
			case *agent.CodexAgent:
				canonical = name == "codex"
			case *agent.ClaudeAgent:
				canonical = name == "claude"
			}
			if !canonical {
				continue
			}
			switch qualification.Agents[name].Mode {
			case "bash":
				restrictedLocalAgents = append(restrictedLocalAgents, name)
			case "file-tools-only":
				restrictedLocalFileToolsAgents = append(restrictedLocalFileToolsAgents, name)
			}
		}
		if len(restrictedLocalAgents) > 0 || len(restrictedLocalFileToolsAgents) > 0 {
			restrictedRuntimes = append(restrictedRuntimes, "local")
		}
	}

	sort.Strings(runtimes)
	providers := make([]string, 0, 2)
	for _, name := range []string{"claude", "codex"} {
		if s.agents.Get(name) != nil {
			providers = append(providers, name)
		}
	}
	durableReplay := s.durableStore != nil && s.eventBroker != nil
	recovery := recoveryCapabilities{
		Version: recoveryCapabilityVersion, DaemonRestart: "unsupported",
		SupportedRuntimes: []string{}, UnsupportedRuntimes: append([]string(nil), runtimes...),
	}
	if dockerReconstruction && durableReplay {
		recovery.DaemonRestart = "docker_only"
		recovery.SupportedRuntimes = []string{"docker"}
		recovery.UnsupportedRuntimes = recovery.UnsupportedRuntimes[:0]
		for _, name := range runtimes {
			if name != "docker" {
				recovery.UnsupportedRuntimes = append(recovery.UnsupportedRuntimes, name)
			}
		}
	}
	plugins := []observer.PluginStatus{}
	if s.observers != nil {
		plugins = s.observers.Status()
	}
	authentication := authenticationCapabilities{Mode: "none", Transport: "none", HTTPTransport: "none", WebSocketTransport: "none"}
	if s.authEnabled {
		authentication = authenticationCapabilities{
			Mode: "bearer_token_file", Transport: "authorization_header",
			HTTPTransport: "authorization_header", WebSocketTransport: "authenticated_subprotocol",
		}
	}
	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": v1Capabilities{
		AgentDVersion: s.version, CommitHash: s.commitHash, APIVersions: []string{"v1"},
		ProviderPermissions: providerPermissionCapabilities{
			ToolPolicyAgents:             []string{"claude"},
			RestrictedLocalQualification: qualification,
			Modes:                        []string{"restricted_docker", "unrestricted"}, RestrictedRuntimes: restrictedRuntimes, RestrictedLocalAgents: restrictedLocalAgents,
			RestrictedLocalFileToolsAgents: restrictedLocalFileToolsAgents,
			EgressAllowlist:                true, EgressDiagnostics: true,
		},
		EventSchemaVersions: []string{eventstream.SchemaVersion}, ExecutionPolicyVersions: []string{LegacyExecutionPolicyVersion, ExecutionPolicyVersion}, NativeProviders: providers,
		LifecycleControls: []string{"start", "list", "inspect", "replay", "attach", "prompt", "steer", "approval", "interrupt", "cancel", "terminate", "resume", "receipt", "maintain", "resume_state_export", "resume_state_import"},
		Runtimes:          runtimes, Replay: replayCapabilities{
			SequenceCursor: durableReplay, StoredThenLive: durableReplay, RestartPersistence: durableReplay,
		},
		DockerReconstruction: dockerReconstruction && durableReplay,
		Recovery:             recovery,
		PluginAPIVersions:    []string{observer.APIVersion}, Plugins: plugins,
		ListenerScope: s.listenerScope, Authentication: authentication,
		SessionMedia: s.sessionMediaCapabilities(),
		Approvals:    s.approvalCapabilities(),
		Questions:    s.questionCapabilities(),
		StructuredOutput: structuredOutputCapabilities{
			Providers: providers, NativeEnforced: true, SchemaHash: "sha256",
			DefaultMaxBytes: DefaultStructuredOutputMaxBytes, MaximumBytes: MaximumStructuredOutputBytes,
			ResultEvent: "output.final", ResultEndpoint: "/api/v1/sessions/{session_id}/result",
		},
		WorkspaceProfiles: []workspaceProfileCapabilities{{
			Name: "ephemeral", Retention: "terminal_receipt", Filesystems: []string{"read_only", "workspace_write"},
			Network: "public_https", HostMounts: false, AmbientCredentials: false,
		}},
		CredentialGrants: []credentialGrantCapabilities{{
			Name: "codex_auth_json", Provider: "codex", RequestEnv: CodexAuthJSONEnv,
			Materialization: "private_session_auth_file", Persistence: "name_only",
		}},
		EgressPolicy: egressPolicyCapabilities{
			PolicyField:            "egress_allowlist",
			PolicyFields:           []string{"execution_policy.egress_allowlist", "provider_permissions.egress_allowlist"},
			DiagnosticPolicyField:  "egress_diagnostics",
			DiagnosticPolicyFields: []string{"execution_policy.egress_diagnostics", "provider_permissions.egress_diagnostics"},
			DiagnosticsDefault:     false, DiagnosticRecordFields: []string{"timestamp", "connect_host"},
			DefaultDeny: true, ExactHostsOnly: true, ProxyRequired: true,
			DirectDNSIPEgress: false, EnvironmentProxyBypass: false,
			ProviderEndpoints: apischema.ProviderEgressEndpoints,
			ToolEndpoints:     map[string][]string{"web_search": {"api.openai.com"}},
		},
		ResourceLimits: resourceLimitCapabilities{
			PolicyField: "resources", Defaults: DefaultResourceLimits, Minimums: MinimumResourceLimits, Maximums: MaximumResourceLimits,
			BreachCode: string(durable.CodeResourceLimitExceeded),
		},
		ContainerLifecycle: containerLifecycleCapabilities{
			MaintainedDocker: dockerReconstruction && durableReplay,
			MaximumIdleTTL:   maxContainerLeaseIdleTTL.String(),
			StoppedCleanup:   stoppedCleanup, StoppedCleanupGrace: defaultStoppedContainerGrace.String(),
			PortableResume: portableResume && durableReplay, ResumeStateSchema: portableResumeSchemaVersion,
			ResumeStateMediaType: PortableResumeContentType,
		},
		Skills: skillCapabilities{
			SchemaVersions: []string{"1.0"}, Modes: []string{"replace"},
			SupportedAgents: []string{"claude", "codex"}, UnsupportedAgents: []string{"autojack"},
			RuntimeEnforcement: map[string]string{"docker": "read_only", "local": "ambient_host"},
			BundleEndpoint:     "/api/v1/skill-bundles/{sha256}",
			MaxArchiveBytes:    skills.MaxArchiveBytes, MaxExpandedBytes: skills.MaxExpandedBytes, MaxFiles: skills.MaxFiles,
			MaxDepth: skills.MaxDepth, MaxEntries: skills.MaxEntries,
		},
		Models:     modelcatalog.Current(),
		CLIUpdates: s.cliUpdateStatus(),
	}})
}

func (s *Server) cliUpdateStatus() *cliupdate.Status {
	if s.cliUpdates == nil {
		return nil
	}
	status := s.cliUpdates.Status()
	return &status
}

func (s *Server) sessionMediaCapabilities() sessionMediaCapabilities {
	storage := "redact"
	if s.persistMedia {
		storage = "preserve"
	}
	return sessionMediaCapabilities{Storage: storage, DiscardMedia: s.durableStore != nil && s.eventBroker != nil}
}
