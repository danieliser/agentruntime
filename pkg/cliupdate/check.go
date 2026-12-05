package cliupdate

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Check runs one update cycle: read versions, decide, build and smoke-test
// overlays, then swap images for new sessions and prune overlays that have
// been unused for the grace period. Providers are independent: a failure for
// one leaves that provider on its current image and is reported, while the
// others still update.
func (u *Updater) Check(ctx context.Context) error {
	if !u.opts.AutoUpdate {
		return nil
	}
	u.runMu.Lock()
	defer u.runMu.Unlock()
	u.setBusy(true)
	defer u.setBusy(false)

	result, changes, err := u.check(ctx)
	now := u.opts.Now().UTC()
	u.mu.Lock()
	u.state.LastCheckAt = &now
	u.state.LastResult = result
	u.state.LastError = ""
	if err != nil {
		u.state.LastError = err.Error()
	}
	u.mu.Unlock()
	if err != nil {
		u.record(Event{At: now, Result: result, Error: err.Error(), Changes: changes})
		u.opts.Logf("cli update %s, affected sessions keep their current images: %v", result, err)
	} else if result == ResultUpdated {
		u.record(Event{At: now, Result: result, Changes: changes})
	}
	for _, change := range changes {
		u.opts.Logf("cli update: new %s sessions now use %s (%s), was %s", change.Provider, change.To, formatVersions(change.Versions), change.From)
	}
	u.prune(ctx)
	u.persist()
	return err
}

func (u *Updater) check(ctx context.Context) (string, []Change, error) {
	var problems []error
	bases := map[string]BaseImage{}
	baseRefs := u.target.BaseProviderImages()
	for _, provider := range sortedKeys(baseRefs) {
		base, err := u.baseImage(ctx, provider, baseRefs[provider])
		if err != nil {
			problems = append(problems, err)
			continue
		}
		bases[provider] = base
	}
	latest := map[string]string{}
	unknown := map[string]bool{}
	for _, cli := range u.opts.CLIs {
		if !cli.Supported || u.opts.Pinned[cli.Name] || !u.carriedAnywhere(cli, bases) {
			continue
		}
		version, err := u.source.Latest(ctx, cli)
		if err != nil {
			problems = append(problems, fmt.Errorf("check %s: %w", cli.Package, err))
			unknown[cli.Name] = true
			continue
		}
		latest[cli.Name] = version
	}
	u.mu.Lock()
	for name, version := range latest {
		if u.state.Latest == nil {
			u.state.Latest = map[string]string{}
		}
		u.state.Latest[name] = version
	}
	u.mu.Unlock()

	// Providers whose release image or CLI versions are unknown keep their
	// current image this cycle.
	decidable := map[string]BaseImage{}
	for provider, base := range bases {
		known := true
		for _, cli := range carried(u.opts.CLIs, provider) {
			known = known && !unknown[cli.Name]
		}
		if known {
			decidable[provider] = base
		}
	}
	current := u.target.ProviderImages()
	active := map[string]ActiveImage{}
	for provider, base := range decidable {
		active[provider] = u.activeImage(ctx, current[provider], base)
	}
	plan, err := Decide(u.opts.CLIs, decidable, active, latest, u.opts.Pinned)
	if err != nil {
		return ResultFailed, nil, errors.Join(append(problems, err)...)
	}
	failed := map[string]bool{}
	for _, build := range plan.Builds {
		if err := u.buildAndSmoke(ctx, build); err != nil {
			problems = append(problems, err)
			failed[build.Provider] = true
		}
	}

	u.mu.Lock()
	overlays := copyMap(u.state.Active)
	u.mu.Unlock()
	var changes []Change
	for _, change := range planChanges(plan, active, bases) {
		if failed[change.Provider] {
			continue
		}
		changes = append(changes, change)
		if change.To == bases[change.Provider].Ref {
			delete(overlays, change.Provider)
		} else {
			overlays[change.Provider] = change.To
		}
	}
	if len(changes) > 0 {
		if err := u.setActive(overlays); err != nil {
			return ResultFailed, nil, errors.Join(append(problems, err)...)
		}
	}
	switch {
	case len(problems) > 0 && len(changes) > 0:
		return ResultPartial, changes, errors.Join(problems...)
	case len(problems) > 0:
		return ResultFailed, nil, errors.Join(problems...)
	case len(changes) > 0:
		return ResultUpdated, changes, nil
	default:
		return ResultCurrent, nil, nil
	}
}

func (u *Updater) carriedAnywhere(cli CLI, bases map[string]BaseImage) bool {
	for _, provider := range cli.Providers {
		if _, ok := bases[provider]; ok {
			return true
		}
	}
	return false
}

// buildAndSmoke builds under a candidate tag and moves the final tag onto it
// only after every CLI it carries reports the expected version, so a failed
// attempt never touches an image that is already in use.
func (u *Updater) buildAndSmoke(ctx context.Context, build Build) error {
	labels := map[string]string{
		LabelAuto: "true", LabelBase: build.Base.Ref, LabelBaseID: build.Base.ID,
		LabelInstalled: strings.Join(sortedKeys(build.Install), ","),
	}
	for name, version := range build.Versions {
		labels[labelVersion+name] = version
	}
	var packages []string
	for _, cli := range u.opts.CLIs {
		if version, ok := build.Install[cli.Name]; ok {
			packages = append(packages, cli.Package+"@"+version)
		}
	}
	final := build.Tag
	candidate := build
	candidate.Tag = final + "-candidate"
	u.opts.Logf("cli update: building %s (%s)", final, formatVersions(build.Install))
	if err := u.images.Build(ctx, candidate, labels, packages); err != nil {
		_ = u.images.Remove(ctx, candidate.Tag)
		return fmt.Errorf("build %s: %w", final, err)
	}
	for _, cli := range carried(u.opts.CLIs, build.Provider) {
		version, err := u.images.CLIVersion(ctx, candidate.Tag, cli.Binary)
		if err == nil && version != build.Versions[cli.Name] {
			err = fmt.Errorf("reported %s, want %s", version, build.Versions[cli.Name])
		}
		if err != nil {
			_ = u.images.Remove(ctx, candidate.Tag)
			return fmt.Errorf("smoke test %s %s --version: %w", final, cli.Binary, err)
		}
	}
	if err := u.images.Tag(ctx, candidate.Tag, final); err != nil {
		_ = u.images.Remove(ctx, candidate.Tag)
		return fmt.Errorf("tag %s: %w", final, err)
	}
	_ = u.images.Remove(ctx, candidate.Tag)
	u.rememberVersions(final, build.Versions)
	return nil
}

// baseImage reads a release image's CLI versions once per image ID.
func (u *Updater) baseImage(ctx context.Context, provider, ref string) (BaseImage, error) {
	info, err := u.images.Inspect(ctx, ref)
	if err != nil {
		return BaseImage{}, fmt.Errorf("release image %s: %w", ref, err)
	}
	u.mu.Lock()
	cached := copyMap(u.state.BaseVersions[info.ID])
	u.mu.Unlock()
	versions := map[string]string{}
	for _, cli := range carried(u.opts.CLIs, provider) {
		if version := cached[cli.Name]; ValidVersion(version) {
			versions[cli.Name] = version
			continue
		}
		version, err := u.images.CLIVersion(ctx, ref, cli.Binary)
		if err != nil {
			return BaseImage{}, fmt.Errorf("read %s version in %s: %w", cli.Name, ref, err)
		}
		versions[cli.Name] = version
	}
	u.mu.Lock()
	if u.state.BaseVersions == nil {
		u.state.BaseVersions = map[string]map[string]string{}
	}
	merged := copyMap(u.state.BaseVersions[info.ID])
	for name, version := range versions {
		merged[name] = version
	}
	u.state.BaseVersions[info.ID] = merged
	u.mu.Unlock()
	u.rememberVersions(ref, versions)
	return BaseImage{Ref: ref, ID: info.ID, Versions: versions}, nil
}

// activeImage reads the CLI versions of the image new sessions use; an
// unreadable overlay reports no versions, which makes Decide rebuild it.
func (u *Updater) activeImage(ctx context.Context, ref string, base BaseImage) ActiveImage {
	if ref == base.Ref {
		return ActiveImage{Ref: ref, Versions: copyMap(base.Versions)}
	}
	info, err := u.images.Inspect(ctx, ref)
	if err != nil {
		return ActiveImage{Ref: ref}
	}
	versions := map[string]string{}
	for name := range base.Versions {
		if version := info.Labels[labelVersion+name]; version != "" {
			versions[name] = version
		}
	}
	return ActiveImage{Ref: ref, Versions: versions}
}
