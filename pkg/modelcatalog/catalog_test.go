package modelcatalog

import (
	"slices"
	"testing"
)

func TestCatalogIsInternallyConsistent(t *testing.T) {
	for name, provider := range Current() {
		if len(provider.Models) == 0 {
			t.Fatalf("%s has no models", name)
		}
		seen := map[string]bool{}
		defaultFound := false
		for _, model := range provider.Models {
			if seen[model.ID] {
				t.Fatalf("%s lists %s twice", name, model.ID)
			}
			seen[model.ID] = true
			if model.InputPerMTok <= 0 || model.OutputPerMTok <= 0 {
				t.Fatalf("%s has no reference price", model.ID)
			}
			if !slices.Contains(model.Efforts, provider.DefaultEffort) {
				t.Fatalf("%s does not support default effort %q", model.ID, provider.DefaultEffort)
			}
			defaultFound = defaultFound || model.ID == provider.DefaultModel
		}
		if !defaultFound {
			t.Fatalf("%s default model %q is not listed", name, provider.DefaultModel)
		}
	}
}

func TestCatalogCurrentModels(t *testing.T) {
	ids := func(provider string) []string {
		var out []string
		for _, model := range Current()[provider].Models {
			out = append(out, model.ID)
		}
		return out
	}
	if got := ids("claude"); !slices.Equal(got, []string{"claude-opus-5-5", "claude-fable-5-2", "claude-sonnet-5-5", "claude-haiku-5-5"}) {
		t.Fatalf("claude models = %v", got)
	}
	if got := Current()["codex"].DefaultModel; got != "gpt-6.2-sol" {
		t.Fatalf("codex default = %q", got)
	}
}

func TestCurrentReturnsACopy(t *testing.T) {
	first := Current()
	first["claude"].Models[0].Efforts[0] = "mutated"
	if Current()["claude"].Models[0].Efforts[0] == "mutated" {
		t.Fatal("Current exposed the shared catalog")
	}
}
