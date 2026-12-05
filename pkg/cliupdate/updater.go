package cliupdate

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Overlay image labels. Overlays inherit the release image's OCI version and
// revision labels, so release admission keeps accepting them.
const (
	LabelAuto      = "io.agentruntime.cli.auto"
	LabelBase      = "io.agentruntime.cli.base"
	LabelBaseID    = "io.agentruntime.cli.base-id"
	LabelInstalled = "io.agentruntime.cli.installed"
	labelVersion   = "io.agentruntime.cli."
)

// DefaultInterval is how often AgentD checks the registry.
const DefaultInterval = 6 * time.Hour

// DefaultPruneGrace keeps a retired overlay long enough for any spawn that
// resolved it just before a swap to create its container.
const DefaultPruneGrace = time.Hour

// ImageInfo is the part of `docker image inspect` the updater reads.
type ImageInfo struct {
	Ref    string
	ID     string
	Labels map[string]string
}

// Images is the Docker surface the updater needs. DockerCLI implements it.
type Images interface {
	Inspect(ctx context.Context, ref string) (ImageInfo, error)
	// CLIVersion runs `<binary> --version` in the image without a network.
	CLIVersion(ctx context.Context, ref, binary string) (string, error)
	Build(ctx context.Context, build Build, labels map[string]string, packages []string) error
	// Tag points dst at the image src names.
	Tag(ctx context.Context, src, dst string) error
	// ListAuto lists the overlay images this updater built.
	ListAuto(ctx context.Context) ([]ImageInfo, error)
	// ContainerImages returns the image references and IDs of every container,
	// running or stopped.
	ContainerImages(ctx context.Context) (map[string]bool, error)
	Remove(ctx context.Context, ref string) error
}

// Target is the runtime whose new sessions follow the updater's images.
type Target interface {
	BaseProviderImages() map[string]string
	ProviderImages() map[string]string
	SetProviderImages(map[string]string) error
}

// VersionSource reports a CLI's latest released version.
type VersionSource interface {
	Latest(ctx context.Context, cli CLI) (string, error)
}

// Options configure an Updater.
type Options struct {
	AutoUpdate bool
	// Pinned lists CLIs (canonical names) that keep their Dockerfile version.
	Pinned   map[string]bool
	Interval time.Duration
	// StartDelay postpones the first check after Run starts.
	StartDelay time.Duration
	// DataDir holds cli-updates.json and cli-updates.jsonl.
	DataDir string
	// SessionImages returns image references that unfinished sessions recorded;
	// pruning keeps them. Optional.
	SessionImages func(context.Context) (map[string]bool, error)
	// PruneGrace is how long an overlay must stay unused after it was
	// retired before it is removed (default 1h; negative prunes at once).
	PruneGrace time.Duration
	CLIs       []CLI
	Logf       func(format string, args ...any)
	Now        func() time.Time
}

// Updater checks for newer CLIs and moves new sessions onto tested images.
type Updater struct {
	target Target
	images Images
	source VersionSource
	opts   Options

	runMu sync.Mutex // one check at a time
	mu    sync.Mutex
	state state
	busy  bool
	next  time.Time
}

// New returns an Updater. It does nothing until Restore, Check or Run is called.
func New(target Target, images Images, source VersionSource, opts Options) *Updater {
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.PruneGrace == 0 {
		opts.PruneGrace = DefaultPruneGrace
	}
	if opts.CLIs == nil {
		opts.CLIs = Registry()
	}
	if opts.Pinned == nil {
		opts.Pinned = map[string]bool{}
	}
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	u := &Updater{target: target, images: images, source: source, opts: opts}
	u.state = loadState(opts.DataDir)
	if !opts.AutoUpdate {
		u.state.LastResult = ResultDisabled
	}
	return u
}

// Restore re-applies overlays from an earlier run when they still exist, were
// built on the current release images and install no CLI that is now pinned.
// Otherwise new sessions use the release images.
func (u *Updater) Restore(ctx context.Context) error {
	u.runMu.Lock()
	defer u.runMu.Unlock()
	u.mu.Lock()
	saved := copyMap(u.state.Active)
	u.mu.Unlock()
	if !u.opts.AutoUpdate || len(saved) == 0 {
		return u.setActive(nil)
	}
	bases := u.target.BaseProviderImages()
	restored := map[string]string{}
	var problems []string
	for provider, ref := range saved {
		baseRef, ok := bases[provider]
		if !ok {
			continue
		}
		if err := u.restorable(ctx, baseRef, ref); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", provider, err))
			continue
		}
		restored[provider] = ref
	}
	if err := u.setActive(restored); err != nil {
		return err
	}
	for _, provider := range sortedKeys(restored) {
		u.opts.Logf("cli update: new %s sessions use %s", provider, restored[provider])
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("kept release images: %s", strings.Join(problems, "; "))
	}
	return nil
}

func (u *Updater) restorable(ctx context.Context, baseRef, ref string) error {
	base, err := u.images.Inspect(ctx, baseRef)
	if err != nil {
		return err
	}
	overlay, err := u.images.Inspect(ctx, ref)
	if err != nil {
		return err
	}
	if overlay.Labels[LabelAuto] != "true" || overlay.Labels[LabelBaseID] != base.ID {
		return fmt.Errorf("%s was not built on the current release image", ref)
	}
	for _, name := range strings.Split(overlay.Labels[LabelInstalled], ",") {
		if u.opts.Pinned[name] {
			return fmt.Errorf("%s installs pinned %s", ref, name)
		}
	}
	versions := map[string]string{}
	for _, cli := range u.opts.CLIs {
		if version := overlay.Labels[labelVersion+cli.Name]; ValidVersion(version) {
			versions[cli.Name] = version
		}
	}
	u.rememberVersions(ref, versions)
	return nil
}

// setActive points new sessions at overlays (provider → ref); providers not
// listed use their release image.
func (u *Updater) setActive(overlays map[string]string) error {
	images := map[string]string{}
	for provider := range u.target.BaseProviderImages() {
		images[provider] = overlays[provider]
	}
	if err := u.target.SetProviderImages(images); err != nil {
		return err
	}
	now := u.opts.Now().UTC()
	u.mu.Lock()
	for provider, ref := range u.state.Active {
		if overlays[provider] != ref {
			u.retireLocked(ref, now)
		}
	}
	u.state.Active = copyMap(overlays)
	u.mu.Unlock()
	return nil
}

// Run checks after StartDelay and then every Interval until ctx ends. When
// auto-update is off it only reads the release images' CLI versions, for
// status, and returns.
func (u *Updater) Run(ctx context.Context) {
	if !u.opts.AutoUpdate {
		u.inventory(ctx)
		return
	}
	delay := u.opts.StartDelay
	for {
		u.mu.Lock()
		u.next = u.opts.Now().Add(delay)
		u.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := u.Check(ctx); err != nil && ctx.Err() == nil {
			u.opts.Logf("cli update: %v", err)
		}
		delay = u.opts.Interval
	}
}

func (u *Updater) setBusy(busy bool) {
	u.mu.Lock()
	u.busy = busy
	u.mu.Unlock()
}

func planChanges(plan Plan, active map[string]ActiveImage, bases map[string]BaseImage) []Change {
	var changes []Change
	for _, provider := range sortedKeys(plan.Targets) {
		target := plan.Targets[provider]
		if active[provider].Ref == target {
			continue
		}
		versions := copyMap(bases[provider].Versions)
		for _, build := range plan.Builds {
			if build.Provider == provider {
				versions = copyMap(build.Versions)
			}
		}
		changes = append(changes, Change{Provider: provider, From: active[provider].Ref, To: target, Versions: versions})
	}
	return changes
}

func formatVersions(versions map[string]string) string {
	parts := make([]string, 0, len(versions))
	for _, name := range sortedKeys(versions) {
		parts = append(parts, name+" "+versions[name])
	}
	return strings.Join(parts, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for key, value := range m {
		out[key] = value
	}
	return out
}

// inventory reads the release images' CLI versions without checking the
// registry, so a pinned daemon still reports what its sessions run, and
// prunes overlays left from before the pin.
func (u *Updater) inventory(ctx context.Context) {
	u.runMu.Lock()
	defer u.runMu.Unlock()
	for provider, ref := range u.target.BaseProviderImages() {
		if _, err := u.baseImage(ctx, provider, ref); err != nil {
			u.opts.Logf("cli update: %v", err)
		}
	}
	u.rememberVersions("", nil)
	u.prune(ctx) // overlays from before the pin, once nothing uses them
	u.persist()
}
