package materialize

import (
	apischema "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/credentials"
)

// callerClaudeAuthEnv names caller-supplied provider auth that always wins over
// the daemon's own token.
var callerClaudeAuthEnv = []string{credentials.ClaudeOAuthTokenEnv, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}

// claudeLaunchEnv returns the daemon's long-lived Claude OAuth token as
// launch-only provider env. It applies only where the credential sync cache
// would apply (Docker Claude without an explicit execution policy), and only
// when no Claude credentials file resolved and the caller supplied no Claude
// auth of its own. Local and restricted-local launches never receive it.
func claudeLaunchEnv(req *apischema.SessionRequest, dataDir string, credentialsResolved bool) (map[string]string, error) {
	if dataDir == "" || credentialsResolved || req.Agent != "claude" ||
		req.ExecutionPolicy != nil || req.Runtime == "local" || restrictedLocal(req) {
		return nil, nil
	}
	for _, name := range callerClaudeAuthEnv {
		if _, supplied := req.Env[name]; supplied {
			return nil, nil
		}
	}
	token, err := credentials.ReadClaudeOAuthToken(dataDir)
	if err != nil || token == "" {
		return nil, err
	}
	return map[string]string{credentials.ClaudeOAuthTokenEnv: token}, nil
}
