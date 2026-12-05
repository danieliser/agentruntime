package cliupdate

import (
	"fmt"
	"sort"
	"strings"
)

// BaseImage is a release image and the CLI versions its Dockerfile pinned.
type BaseImage struct {
	Ref      string
	ID       string
	Versions map[string]string
}

// ActiveImage is the image new sessions of one provider currently start from.
type ActiveImage struct {
	Ref      string
	Versions map[string]string
}

// Build describes one overlay image to build on top of a release image.
type Build struct {
	Provider string
	Base     BaseImage
	Tag      string
	// Install lists the CLIs (name → version) installed over the base.
	Install map[string]string
	// Versions lists every CLI version the finished image carries.
	Versions map[string]string
}

// Plan is the outcome of one update decision. Targets holds the image each
// provider should use once every build has passed its smoke test.
type Plan struct {
	Builds  []Build
	Targets map[string]string
}

// Changed reports whether the plan moves any provider off its active image.
func (p Plan) Changed(active map[string]ActiveImage) bool {
	for provider, target := range p.Targets {
		if active[provider].Ref != target {
			return true
		}
	}
	return false
}

// Decide chooses, per provider image, whether new sessions use the release
// image, the current overlay or a new overlay. A CLI moves only when it is not
// pinned and the registry's latest version is newer than the release pin, so a
// registry rollback below the Dockerfile pin returns to the release image.
func Decide(clis []CLI, bases map[string]BaseImage, active map[string]ActiveImage, latest map[string]string, pinned map[string]bool) (Plan, error) {
	plan := Plan{Targets: map[string]string{}}
	providers := make([]string, 0, len(bases))
	for provider := range bases {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		base := bases[provider]
		carriedCLIs := carried(clis, provider)
		want := map[string]string{}
		install := map[string]string{}
		for _, cli := range carriedCLIs {
			current, ok := base.Versions[cli.Name]
			if !ok || !ValidVersion(current) {
				return Plan{}, fmt.Errorf("release image %s has no readable %s version", base.Ref, cli.Name)
			}
			want[cli.Name] = current
			if pinned[cli.Name] {
				continue
			}
			candidate, ok := latest[cli.Name]
			if !ok {
				return Plan{}, fmt.Errorf("latest %s version unknown", cli.Name)
			}
			// Prereleases are never picked up automatically.
			if ValidVersion(candidate) && !strings.Contains(candidate, "-") && Newer(candidate, current) {
				want[cli.Name] = candidate
				install[cli.Name] = candidate
			}
		}
		if len(install) == 0 {
			plan.Targets[provider] = base.Ref
			continue
		}
		if current := active[provider]; current.Ref != base.Ref && sameVersions(current.Versions, want) {
			plan.Targets[provider] = current.Ref
			continue
		}
		tag, err := OverlayTag(base.Ref, carriedCLIs, want)
		if err != nil {
			return Plan{}, err
		}
		plan.Targets[provider] = tag
		plan.Builds = append(plan.Builds, Build{Provider: provider, Base: base, Tag: tag, Install: install, Versions: want})
	}
	return plan, nil
}

func sameVersions(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range b {
		if a[key] != value {
			return false
		}
	}
	return true
}
