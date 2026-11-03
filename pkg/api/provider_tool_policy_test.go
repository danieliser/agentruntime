package api

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
)

func toolRequest(t *testing.T, agentName, policy string) SessionRequest {
	t.Helper()
	var req SessionRequest
	if err := json.Unmarshal([]byte(`{"agent":"`+agentName+`","runtime":"docker","work_dir":"/project","provider_permissions":{"mode":"restricted","approval_policy":"on-request",`+policy+`}}`), &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRestrictedDockerClaudeExactToolInventory(t *testing.T) {
	for _, policy := range []string{`"allowed_tools":["Read","Write"],"denied_tools":["Write"]`, `"allowed_tools":[]`, `"denied_tools":["Bash"]`} {
		req := toolRequest(t, "claude", policy)
		if err := validateProviderPermissions(&req, "docker"); err != nil {
			t.Fatal(err)
		}
		resolved, err := resolveNativeExecution(req, &agent.ClaudeAgent{}, "/workspace", "")
		if err != nil {
			t.Fatal(err)
		}
		cmd := resolved.Command
		if policy == `"allowed_tools":[]` {
			i := slices.Index(cmd, "--tools")
			if i < 0 || i+1 >= len(cmd) || cmd[i+1] != "" {
				t.Fatalf("empty inventory lost: %q", cmd)
			}
		} else {
			i := slices.Index(cmd, "--disallowedTools")
			if i < 0 || i+1 >= len(cmd) {
				t.Fatalf("deny list lost: %q", cmd)
			}
		}
		if slices.Contains(cmd, "--dangerously-skip-permissions") || slices.Contains(cmd, "--allowedTools") {
			t.Fatalf("tool inventory became preapproval: %q", cmd)
		}
	}
}

func TestRestrictedDockerToolPolicyFailsClosed(t *testing.T) {
	for _, tc := range []struct{ agent, policy string }{
		{"codex", `"allowed_tools":["Read"]`},
		{"codex", `"allowed_tools":[]`},
		{"codex", `"denied_tools":["Bash"]`},
		{"claude", `"allowed_tools":["Read","Read"]`},
		{"claude", `"allowed_tools":["Read,Write"]`},
		{"claude", `"denied_tools":["Bash(*)"]`},
		{"claude", `"allowed_tools":[""]`},
	} {
		req := toolRequest(t, tc.agent, tc.policy)
		if err := validateProviderPermissions(&req, "docker"); !durable.IsCode(err, durable.CodeExecutionPolicyUnsupported) {
			t.Errorf("%s %s accepted: %v", tc.agent, tc.policy, err)
		}
	}
	req := toolRequest(t, "claude", `"denied_tools":["Bash"]`)
	req.ProviderPermissions.Mode = "unrestricted"
	req.ProviderPermissions.ApprovalPolicy = "never"
	if err := validateProviderPermissions(&req, "docker"); !durable.IsCode(err, durable.CodeExecutionPolicyUnsupported) {
		t.Errorf("unrestricted tool policy accepted: %v", err)
	}
}

func TestToolInventoryManifestPreservesEmptyAndResume(t *testing.T) {
	omitted := toolRequest(t, "claude", `"denied_tools":[]`)
	empty := toolRequest(t, "claude", `"allowed_tools":[]`)
	_, _, omittedHash, err := durableRequestManifest(omitted, "docker")
	if err != nil {
		t.Fatal(err)
	}
	manifest, _, emptyHash, err := durableRequestManifest(empty, "docker")
	if err != nil {
		t.Fatal(err)
	}
	if omittedHash == emptyHash {
		t.Fatal("empty tool inventory collapsed into omitted/default inventory")
	}
	var restored SessionRequest
	if err := json.Unmarshal(manifest, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ProviderPermissions.AllowedTools == nil || len(*restored.ProviderPermissions.AllowedTools) != 0 {
		t.Fatal("stored manifest lost empty inventory")
	}
	for _, providerID := range []string{"", "saved-provider"} {
		resolved, err := resolveNativeExecution(restored, &agent.ClaudeAgent{}, "/workspace", providerID)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.Index(resolved.Command, "--tools")
		if index < 0 || resolved.Command[index+1] != "" {
			t.Fatal("resume widened empty inventory")
		}
	}
}
