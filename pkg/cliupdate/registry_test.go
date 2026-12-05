package cliupdate

import "testing"

func TestParseVersionReadsCLIOutput(t *testing.T) {
	for output, want := range map[string]string{
		"2.1.337 (Claude Code)\n": "2.1.337",
		"codex-cli 0.174.0":       "0.174.0",
		"cursor 1.2.3-beta.4":     "1.2.3-beta.4",
	} {
		if got, ok := ParseVersion(output); !ok || got != want {
			t.Fatalf("ParseVersion(%q) = %q, %v", output, got, ok)
		}
	}
	if _, ok := ParseVersion("no version here"); ok {
		t.Fatal("parsed a version from nothing")
	}
}

func TestNewerComparesNumerically(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"2.1.340", "2.1.337", true},
		{"2.10.0", "2.9.9", true},
		{"2.1.337", "2.1.337", false},
		{"2.1.336", "2.1.337", false},
		{"1.0.0", "1.0.0-rc.1", true},
		{"1.0.0-rc.1", "1.0.0", false},
	}
	for _, tc := range cases {
		if got := Newer(tc.a, tc.b); got != tc.want {
			t.Fatalf("Newer(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}

func TestOverlayTagNamesCLIVersions(t *testing.T) {
	clis := Registry()
	tag, err := OverlayTag("agentruntime-agent:2.6.3", clis, map[string]string{"claude-code": "2.1.340", "codex": "0.175.0"})
	if err != nil || tag != "agentruntime-agent:2.6.3-cc2.1.340-cx0.175.0" {
		t.Fatalf("tag = %q, %v", tag, err)
	}
	tag, err = OverlayTag("registry.local:5000/agentruntime-agent-claude", clis, map[string]string{"claude-code": "2.1.340"})
	if err != nil || tag != "registry.local:5000/agentruntime-agent-claude:latest-cc2.1.340" {
		t.Fatalf("tag = %q, %v", tag, err)
	}
	if _, err := OverlayTag("agent@sha256:abc", clis, map[string]string{"codex": "1.0.0"}); err == nil {
		t.Fatal("digest-pinned base accepted")
	}
	if _, err := OverlayTag("agent:1", clis, map[string]string{"codex": "1.0.0;rm"}); err == nil {
		t.Fatal("unsafe version accepted")
	}
}

func TestParsePinsAcceptsAliasesAndAll(t *testing.T) {
	all, pins, err := ParsePins(" claude , codex ")
	if err != nil || all || !pins["claude-code"] || !pins["codex"] {
		t.Fatalf("pins = %v %v %v", all, pins, err)
	}
	all, _, err = ParsePins("all")
	if err != nil || !all {
		t.Fatalf("all = %v %v", all, err)
	}
	if all, pins, err := ParsePins("none"); err != nil || all || len(pins) != 0 {
		t.Fatalf("none = %v %v %v", all, pins, err)
	}
	if _, _, err := ParsePins("claude,vim"); err == nil {
		t.Fatal("unknown CLI accepted")
	}
	if _, pins, err := ParsePins("cursor"); err != nil || !pins["cursor"] {
		t.Fatalf("cursor pin = %v %v", pins, err)
	}
}

func TestCursorIsAnUnsupportedHook(t *testing.T) {
	for _, cli := range Registry() {
		if cli.Name == "cursor" && (cli.Supported || len(cli.Providers) != 0 || cli.Note == "") {
			t.Fatalf("cursor must stay an explained, unsupported hook: %+v", cli)
		}
	}
}
