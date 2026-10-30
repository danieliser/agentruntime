package api

import (
	"encoding/json"

	"github.com/danieliser/agentruntime/pkg/runtime"
)

// v1ProviderEgress reports the effective egress contract of a session's network
// grant: what the caller named, what the proxy permits and the pinned identity.
type v1ProviderEgress struct {
	Source         string   `json:"source"`
	CallerHosts    []string `json:"caller_hosts"`
	EffectiveHosts []string `json:"effective_hosts"`
	Diagnostics    bool     `json:"egress_diagnostics"`
	PolicyHash     string   `json:"policy_hash"`
}

// providerEgressView derives the view from the stored request manifest. Sessions
// without an egress grant report nil. Execution policies keep their stored hash.
func providerEgressView(manifest json.RawMessage, executionPolicyHash string) *v1ProviderEgress {
	var request SessionRequest
	if len(manifest) == 0 || json.Unmarshal(manifest, &request) != nil {
		return nil
	}
	grant, ok, err := runtime.EgressGrantFor(&request)
	if err != nil || !ok {
		return nil
	}
	view := &v1ProviderEgress{
		Source: "provider_permissions", EffectiveHosts: grant.Hosts,
		Diagnostics: grant.Diagnostics, PolicyHash: grant.Hash,
	}
	if request.ExecutionPolicy != nil {
		view.Source = "execution_policy"
		view.CallerHosts = request.ExecutionPolicy.EgressAllowlist
		if executionPolicyHash != "" {
			view.PolicyHash = executionPolicyHash
		}
	} else {
		view.CallerHosts = request.ProviderPermissions.EgressAllowlist
	}
	view.CallerHosts = emptyIfNil(view.CallerHosts)
	return view
}
