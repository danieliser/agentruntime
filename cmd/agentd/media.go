package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
)

func redactMediaOption(flags *flag.FlagSet) *bool {
	return flags.Bool("redact-media", false, "Store image, audio and document metadata without keeping their payloads")
}

// configuredRedactMedia applies AGENTD_REDACT_MEDIA over the flag.
func configuredRedactMedia(flagValue bool) (bool, error) {
	raw := os.Getenv("AGENTD_REDACT_MEDIA")
	if raw == "" {
		return flagValue, nil
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("AGENTD_REDACT_MEDIA must be a boolean")
	}
	return parsed, nil
}
