package main

import (
	"flag"
	"testing"
)

func TestConfiguredRedactMediaDefaultsOff(t *testing.T) {
	t.Setenv("AGENTD_REDACT_MEDIA", "")
	flags := flag.NewFlagSet("agentd", flag.ContinueOnError)
	option := redactMediaOption(flags)
	if got, err := configuredRedactMedia(*option); err != nil || got {
		t.Fatalf("default = %v, %v", got, err)
	}
	if err := flags.Parse([]string{"--redact-media"}); err != nil {
		t.Fatal(err)
	}
	if got, err := configuredRedactMedia(*option); err != nil || !got {
		t.Fatalf("explicit flag = %v, %v", got, err)
	}
	t.Setenv("AGENTD_REDACT_MEDIA", "false")
	if got, err := configuredRedactMedia(*option); err != nil || got {
		t.Fatalf("env false = %v, %v", got, err)
	}
	t.Setenv("AGENTD_REDACT_MEDIA", "true")
	if got, err := configuredRedactMedia(false); err != nil || !got {
		t.Fatalf("env true = %v, %v", got, err)
	}
	t.Setenv("AGENTD_REDACT_MEDIA", "maybe")
	if _, err := configuredRedactMedia(*option); err == nil {
		t.Fatal("invalid env accepted")
	}
}
