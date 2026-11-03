package api

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
)

// No credentials, mounts, network or user messages: this measures the pinned
// provider's effective rules without making a model call.
func TestDockerClaudeToolPolicyNoTurn(t *testing.T) {
	if os.Getenv("AGENTRUNTIME_DOCKER_INTEGRATION") != "1" {
		t.Skip("set AGENTRUNTIME_DOCKER_INTEGRATION=1")
	}
	for _, tc := range []struct {
		name, policy    string
		denied, allowed []string
	}{
		{"deny wins", `"allowed_tools":["Read","Write"],"denied_tools":["Write"]`, []string{"Write", "Bash"}, []string{"Read"}},
		{"empty inventory", `"allowed_tools":[]`, []string{"Read", "Write", "Bash"}, nil},
		{"deny only", `"denied_tools":["Bash"]`, []string{"Bash"}, []string{"Read", "Write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := toolRequest(t, "claude", tc.policy)
			if err := validateProviderPermissions(&req, "docker"); err != nil {
				t.Fatal(err)
			}
			resolved, err := resolveNativeExecution(req, &agent.ClaudeAgent{}, "/workspace", "")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := []string{"run", "--rm", "--network", "none", "-i", "--entrypoint", "sh", "agentruntime-agent:2.6.0", "-c", `printf '{}' > /home/agent/.claude.json; exec "$@"`, "--"}
			args = append(args, resolved.Command...)
			cmd := exec.CommandContext(ctx, "docker", args...)
			cmd.Stdin = strings.NewReader("{\"type\":\"control_request\",\"request_id\":\"init\",\"request\":{\"subtype\":\"initialize\"}}\n{\"type\":\"control_request\",\"request_id\":\"rules\",\"request\":{\"subtype\":\"list_permission_rules\"}}\n")
			output, err := cmd.Output()
			if err != nil {
				t.Fatalf("no-turn bootstrap: %v", err)
			}
			denied := map[string]bool{}
			found := false
			for _, line := range strings.Split(string(output), "\n") {
				var message struct {
					Response struct {
						ID      string `json:"request_id"`
						Subtype string `json:"subtype"`
						Result  struct {
							State struct {
								Rules []struct {
									Behavior string `json:"behavior"`
									Rule     string `json:"rule"`
								} `json:"rules"`
							} `json:"state"`
						} `json:"response"`
					} `json:"response"`
				}
				if json.Unmarshal([]byte(line), &message) != nil || message.Response.ID != "rules" {
					continue
				}
				if message.Response.Subtype != "success" {
					t.Fatal("provider refused rule readback")
				}
				found = true
				for _, rule := range message.Response.Result.State.Rules {
					if rule.Behavior == "deny" {
						denied[rule.Rule] = true
					}
				}
			}
			if !found {
				t.Fatal("missing effective rule readback")
			}
			for _, tool := range tc.denied {
				if !denied[tool] {
					t.Errorf("%s is not denied", tool)
				}
			}
			for _, tool := range tc.allowed {
				if denied[tool] {
					t.Errorf("%s unexpectedly denied", tool)
				}
			}
		})
	}
}
