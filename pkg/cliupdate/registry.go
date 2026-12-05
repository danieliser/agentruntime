// Package cliupdate keeps the provider CLIs inside AgentD's Docker images
// current. It checks the npm registry on an interval, builds overlay images on
// top of the release images with the newer CLIs, smoke-tests them and only then
// points new sessions at them. Pins keep the Dockerfile versions.
package cliupdate

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Image recipes, matching docker/Dockerfile.agent's AGENTD_PROVIDER values.
const (
	ProviderAll    = "all"
	ProviderClaude = "claude"
	ProviderCodex  = "codex"
)

// CLI is one provider command-line tool carried by AgentD's agent images.
type CLI struct {
	Name    string `json:"name"`
	Package string `json:"package,omitempty"`
	Binary  string `json:"binary"`
	// Providers lists the image recipes that install this CLI.
	Providers []string `json:"providers,omitempty"`
	Supported bool     `json:"supported"`
	Note      string   `json:"note,omitempty"`
	// TagPrefix marks this CLI's version in overlay image tags.
	TagPrefix string `json:"-"`
}

// Registry lists the CLIs AgentD knows about, in tag order.
//
// Cursor is a hook only: AgentD has no Cursor provider or image recipe. To
// support it, add an image recipe, give the entry a Providers list, a Package
// (or a VersionSource that understands Cursor's installer), a TagPrefix and set
// Supported.
func Registry() []CLI {
	return []CLI{
		{Name: "claude-code", Package: "@anthropic-ai/claude-code", Binary: "claude", Providers: []string{ProviderAll, ProviderClaude}, Supported: true, TagPrefix: "cc"},
		{Name: "codex", Package: "@openai/codex", Binary: "codex", Providers: []string{ProviderAll, ProviderCodex}, Supported: true, TagPrefix: "cx"},
		{Name: "cursor", Binary: "cursor-agent", Supported: false, Note: "AgentD has no Cursor provider, so there is nothing to update"},
	}
}

var cliAliases = map[string]string{"claude": "claude-code", "cursor-agent": "cursor"}

// CanonicalName resolves a CLI name or alias (claude → claude-code).
func CanonicalName(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if alias, ok := cliAliases[name]; ok {
		name = alias
	}
	for _, cli := range Registry() {
		if cli.Name == name {
			return name, true
		}
	}
	return "", false
}

// ParsePins reads a comma-separated pin list. "all" (or "true") pins every CLI,
// which turns auto-update off; "none" pins nothing.
func ParsePins(raw string) (all bool, pins map[string]bool, err error) {
	pins = map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		switch part {
		case "":
			continue
		case "all", "true", "1", "yes":
			all = true
			continue
		case "none":
			continue
		}
		name, ok := CanonicalName(part)
		if !ok {
			return false, nil, fmt.Errorf("unknown CLI %q in pin list (known: claude-code, codex, cursor, all, none)", part)
		}
		pins[name] = true
	}
	return all, pins, nil
}

var (
	versionPattern = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?\b`)
	exactVersion   = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?$`)
	tagPattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// ValidVersion accepts plain semantic versions with an optional prerelease,
// the only characters that may enter an image tag or an npm install argument.
func ValidVersion(version string) bool {
	return len(version) <= 40 && exactVersion.MatchString(version)
}

// ParseVersion finds the first semantic version in a CLI's --version output,
// for example "2.1.337 (Claude Code)" or "codex-cli 0.174.0".
func ParseVersion(output string) (string, bool) {
	version := versionPattern.FindString(output)
	return version, version != "" && ValidVersion(version)
}

// Newer reports whether candidate is a higher version than current.
func Newer(candidate, current string) bool {
	return compareVersions(candidate, current) > 0
}

func compareVersions(a, b string) int {
	aCore, aPre, _ := strings.Cut(a, "-")
	bCore, bPre, _ := strings.Cut(b, "-")
	aParts, bParts := strings.Split(aCore, "."), strings.Split(bCore, ".")
	for i := 0; i < 3; i++ {
		x, y := part(aParts, i), part(bParts, i)
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	switch {
	case aPre == bPre:
		return 0
	case aPre == "":
		return 1
	case bPre == "":
		return -1
	case aPre > bPre:
		return 1
	default:
		return -1
	}
}

func part(parts []string, index int) int {
	if index >= len(parts) {
		return 0
	}
	value, err := strconv.Atoi(parts[index])
	if err != nil {
		return 0
	}
	return value
}

// OverlayTag names an overlay image after its base and the CLI versions it
// carries, for example agentruntime-agent:2.6.3-cc2.1.340-cx0.175.0.
func OverlayTag(base string, clis []CLI, versions map[string]string) (string, error) {
	if strings.Contains(base, "@") {
		return "", fmt.Errorf("base image %q is pinned by digest and cannot name an overlay", base)
	}
	repository, tag := base, "latest"
	if slash, colon := strings.LastIndex(base, "/"), strings.LastIndex(base, ":"); colon > slash {
		repository, tag = base[:colon], base[colon+1:]
	}
	for _, cli := range clis {
		version, ok := versions[cli.Name]
		if !ok || cli.TagPrefix == "" {
			continue
		}
		if !ValidVersion(version) {
			return "", fmt.Errorf("invalid %s version %q", cli.Name, version)
		}
		tag += "-" + cli.TagPrefix + version
	}
	if !tagPattern.MatchString(tag) {
		return "", fmt.Errorf("overlay tag %q is not a valid Docker tag", tag)
	}
	return repository + ":" + tag, nil
}

// carried returns the supported CLIs a provider image installs, in tag order.
func carried(clis []CLI, provider string) []CLI {
	var out []CLI
	for _, cli := range clis {
		if !cli.Supported {
			continue
		}
		for _, candidate := range cli.Providers {
			if candidate == provider {
				out = append(out, cli)
				break
			}
		}
	}
	return out
}
