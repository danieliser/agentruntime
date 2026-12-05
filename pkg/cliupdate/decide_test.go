package cliupdate

import (
	"reflect"
	"testing"
)

func releaseBases() map[string]BaseImage {
	return map[string]BaseImage{
		ProviderAll:    {Ref: "agent:2.6.3", ID: "sha256:all", Versions: map[string]string{"claude-code": "2.1.337", "codex": "0.174.0"}},
		ProviderClaude: {Ref: "agent-claude:2.6.3", ID: "sha256:claude", Versions: map[string]string{"claude-code": "2.1.337"}},
		ProviderCodex:  {Ref: "agent-codex:2.6.3", ID: "sha256:codex", Versions: map[string]string{"codex": "0.174.0"}},
	}
}

func onRelease(bases map[string]BaseImage) map[string]ActiveImage {
	active := map[string]ActiveImage{}
	for provider, base := range bases {
		active[provider] = ActiveImage{Ref: base.Ref, Versions: base.Versions}
	}
	return active
}

func TestDecideBuildsOnlyImagesCarryingANewerCLI(t *testing.T) {
	bases := releaseBases()
	plan, err := Decide(Registry(), bases, onRelease(bases), map[string]string{"claude-code": "2.1.340", "codex": "0.174.0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		ProviderAll:    "agent:2.6.3-cc2.1.340-cx0.174.0",
		ProviderClaude: "agent-claude:2.6.3-cc2.1.340",
		ProviderCodex:  "agent-codex:2.6.3",
	}
	if !reflect.DeepEqual(plan.Targets, want) {
		t.Fatalf("targets = %v", plan.Targets)
	}
	if len(plan.Builds) != 2 {
		t.Fatalf("builds = %+v", plan.Builds)
	}
	for _, build := range plan.Builds {
		if !reflect.DeepEqual(build.Install, map[string]string{"claude-code": "2.1.340"}) {
			t.Fatalf("%s installs %v", build.Provider, build.Install)
		}
	}
}

func TestDecideHonorsPerCLIPins(t *testing.T) {
	bases := releaseBases()
	latest := map[string]string{"codex": "0.175.0"}
	plan, err := Decide(Registry(), bases, onRelease(bases), latest, map[string]bool{"claude-code": true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Targets[ProviderClaude] != "agent-claude:2.6.3" {
		t.Fatalf("pinned claude image moved to %s", plan.Targets[ProviderClaude])
	}
	if plan.Targets[ProviderAll] != "agent:2.6.3-cc2.1.337-cx0.175.0" {
		t.Fatalf("all image = %s", plan.Targets[ProviderAll])
	}
	for _, build := range plan.Builds {
		if _, ok := build.Install["claude-code"]; ok {
			t.Fatalf("pinned CLI installed in %s", build.Tag)
		}
	}
}

func TestDecideNeverDowngradesBelowTheDockerfilePin(t *testing.T) {
	bases := releaseBases()
	plan, err := Decide(Registry(), bases, onRelease(bases), map[string]string{"claude-code": "2.1.300", "codex": "0.170.0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Builds) != 0 || plan.Changed(onRelease(bases)) {
		t.Fatalf("older registry versions changed images: %+v", plan)
	}
}

func TestDecideKeepsAnOverlayThatIsAlreadyCurrent(t *testing.T) {
	bases := releaseBases()
	active := onRelease(bases)
	active[ProviderCodex] = ActiveImage{Ref: "agent-codex:2.6.3-cx0.175.0", Versions: map[string]string{"codex": "0.175.0"}}
	latest := map[string]string{"claude-code": "2.1.337", "codex": "0.175.0"}
	plan, err := Decide(Registry(), map[string]BaseImage{ProviderCodex: bases[ProviderCodex]}, active, latest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Builds) != 0 || plan.Targets[ProviderCodex] != "agent-codex:2.6.3-cx0.175.0" {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestDecideFailsWithoutEveryLatestVersion(t *testing.T) {
	bases := releaseBases()
	if _, err := Decide(Registry(), bases, onRelease(bases), map[string]string{"claude-code": "2.1.340"}, nil); err == nil {
		t.Fatal("decided without the codex version")
	}
}

func TestDecideIgnoresPrereleases(t *testing.T) {
	bases := releaseBases()
	plan, err := Decide(Registry(), bases, onRelease(bases), map[string]string{"claude-code": "2.2.0-beta.1", "codex": "0.174.0"}, nil)
	if err != nil || len(plan.Builds) != 0 {
		t.Fatalf("prerelease picked up: %+v, %v", plan, err)
	}
}
