package docker_test

import (
	"os"
	"strings"
	"testing"
)

// The Docker CLI pins must match the host versions used to qualify current
// model support (`codex debug models`, the Claude model catalog). A source
// change must update this qualification guard.
const (
	qualifiedCodex      = "@openai/codex@0.174.0"
	qualifiedClaudeCode = "@anthropic-ai/claude-code@2.1.337"
	qualifiedBaseImage  = "FROM node:26-slim@sha256:0266f6c9d930c7e62881a56f737231ea23fc02b0e96703da0784a09032f71389"
)

func TestAgentImageUsesQualifiedVersions(t *testing.T) {
	raw, err := os.ReadFile("Dockerfile.agent")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(raw)
	if !strings.HasPrefix(contents, qualifiedBaseImage+"\n") {
		t.Fatalf("Dockerfile.agent must start with %q", qualifiedBaseImage)
	}
	if strings.Contains(contents, "@latest") {
		t.Fatal("agent image must pin exact CLI versions")
	}
	want := map[string][]string{
		"all)":    {qualifiedClaudeCode, qualifiedCodex},
		"codex)":  {qualifiedCodex},
		"claude)": {qualifiedClaudeCode},
	}
	for provider, pins := range want {
		found := false
		for _, line := range strings.Split(contents, "\n") {
			if !strings.Contains(line, provider) {
				continue
			}
			found = true
			for _, pin := range pins {
				if !strings.Contains(line, pin) {
					t.Fatalf("%s must install %s", provider, pin)
				}
			}
		}
		if !found {
			t.Fatalf("missing %s provider recipe", provider)
		}
	}
}
