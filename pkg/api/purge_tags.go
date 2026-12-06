package api

import (
	"encoding/json"
	"strings"

	"github.com/danieliser/agentruntime/pkg/durable"
)

func validPurgeTag(tag string) bool {
	key, value, hasValue := strings.Cut(tag, "=")
	return key != "" && strings.TrimSpace(key) == key && (!hasValue || value != "")
}

// A bare tag selects any session with that key. key=value selects one value.
func matchesPurgeTag(stored durable.Session, selector string) bool {
	var manifest struct {
		Tags map[string]string `json:"tags"`
	}
	if err := json.Unmarshal(stored.RequestManifest, &manifest); err != nil {
		return false
	}
	key, value, hasValue := strings.Cut(selector, "=")
	actual, exists := manifest.Tags[key]
	return exists && (!hasValue || actual == value)
}
