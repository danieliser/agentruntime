package client

import (
	"encoding/json"
	"testing"
)

func TestCapabilitiesDecodeModelCatalog(t *testing.T) {
	var capabilities Capabilities
	raw := `{"models":{"claude":{"models":[{"id":"claude-opus-5-5","efforts":["low","max"],"fast":true}],"default_model":"claude-opus-5-5","default_effort":"high"}}}`
	if err := json.Unmarshal([]byte(raw), &capabilities); err != nil {
		t.Fatal(err)
	}
	claude := capabilities.Models["claude"]
	if claude.DefaultModel != "claude-opus-5-5" || len(claude.Models) != 1 || !claude.Models[0].Fast || claude.Models[0].Efforts[1] != "max" {
		t.Fatalf("decoded models = %+v", capabilities.Models)
	}
}
