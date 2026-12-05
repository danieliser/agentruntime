package cliupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeImages struct {
	mu         sync.Mutex
	images     map[string]ImageInfo
	versions   map[string]map[string]string // ref → binary → version
	containers map[string]bool
	buildErr   error
	failTag    string // builds whose tag contains this fail
	smokeLie   string // version every overlay reports, when set
	builds     []string
	removed    []string // final overlay tags removed (candidates excluded)
}

func newFakeImages() *fakeImages {
	f := &fakeImages{images: map[string]ImageInfo{}, versions: map[string]map[string]string{}, containers: map[string]bool{}}
	f.add("agent:2.6.3", "sha256:all", nil, map[string]string{"claude": "2.1.337", "codex": "0.174.0"})
	f.add("agent-claude:2.6.3", "sha256:claude", nil, map[string]string{"claude": "2.1.337"})
	f.add("agent-codex:2.6.3", "sha256:codex", nil, map[string]string{"codex": "0.174.0"})
	return f
}

func (f *fakeImages) add(ref, id string, labels map[string]string, versions map[string]string) {
	f.images[ref] = ImageInfo{Ref: ref, ID: id, Labels: labels}
	f.versions[ref] = versions
}

func (f *fakeImages) Inspect(_ context.Context, ref string) (ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.images[ref]
	if !ok {
		return ImageInfo{}, errors.New("no such image")
	}
	return info, nil
}

func (f *fakeImages) CLIVersion(_ context.Context, ref, binary string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, overlay := f.images[ref].Labels[LabelAuto]; overlay && f.smokeLie != "" {
		return f.smokeLie, nil
	}
	version, ok := f.versions[ref][binary]
	if !ok {
		return "", errors.New("binary not found")
	}
	return version, nil
}

func (f *fakeImages) Build(_ context.Context, build Build, labels map[string]string, packages []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.builds = append(f.builds, build.Tag+" "+strings.Join(packages, " "))
	if f.buildErr != nil {
		return f.buildErr
	}
	if f.failTag != "" && strings.Contains(build.Tag, f.failTag) {
		return errors.New("npm ERR! " + f.failTag)
	}
	versions := map[string]string{}
	for _, cli := range Registry() {
		if version, ok := build.Versions[cli.Name]; ok {
			versions[cli.Binary] = version
		}
	}
	f.images[build.Tag] = ImageInfo{Ref: build.Tag, ID: "sha256:" + build.Tag, Labels: labels}
	f.versions[build.Tag] = versions
	return nil
}

func (f *fakeImages) Tag(_ context.Context, src, dst string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.images[src]
	if !ok {
		return errors.New("no such image")
	}
	info.Ref = dst
	f.images[dst] = info
	f.versions[dst] = f.versions[src]
	return nil
}

func (f *fakeImages) ListAuto(context.Context) ([]ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ImageInfo
	for _, info := range f.images {
		if info.Labels[LabelAuto] == "true" {
			out = append(out, info)
		}
	}
	return out, nil
}

func (f *fakeImages) ContainerImages(context.Context) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for ref := range f.containers {
		out[ref] = true
	}
	return out, nil
}

func (f *fakeImages) Remove(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[ref] {
		return errors.New("image is being used by a container")
	}
	delete(f.images, ref)
	if !strings.HasSuffix(ref, "-candidate") {
		f.removed = append(f.removed, ref)
	}
	return nil
}

type fakeTarget struct {
	mu     sync.Mutex
	base   map[string]string
	images map[string]string
}

func newFakeTarget() *fakeTarget {
	base := map[string]string{ProviderAll: "agent:2.6.3", ProviderClaude: "agent-claude:2.6.3", ProviderCodex: "agent-codex:2.6.3"}
	return &fakeTarget{base: base, images: copyMap(base)}
}

func (t *fakeTarget) BaseProviderImages() map[string]string { return copyMap(t.base) }
func (t *fakeTarget) ProviderImages() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return copyMap(t.images)
}
func (t *fakeTarget) SetProviderImages(images map[string]string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for provider, ref := range images {
		if ref == "" {
			ref = t.base[provider]
		}
		t.images[provider] = ref
	}
	return nil
}

type fakeSource struct {
	latest map[string]string
	err    error
	calls  []string
}

func (s *fakeSource) Latest(_ context.Context, cli CLI) (string, error) {
	s.calls = append(s.calls, cli.Name)
	if s.err != nil {
		return "", s.err
	}
	return s.latest[cli.Name], nil
}

func newTestUpdater(t *testing.T, images *fakeImages, target *fakeTarget, source *fakeSource, opts Options) *Updater {
	t.Helper()
	opts.AutoUpdate = true
	if opts.DataDir == "" {
		opts.DataDir = t.TempDir()
	}
	opts.Logf = t.Logf
	if opts.PruneGrace == 0 {
		opts.PruneGrace = -1
	}
	return New(target, images, source, opts)
}

func TestCheckBuildsSmokeTestsThenSwapsNewSessionImages(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.340", "codex": "0.174.0"}}
	u := newTestUpdater(t, images, target, source, Options{})
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := target.ProviderImages()
	if got[ProviderClaude] != "agent-claude:2.6.3-cc2.1.340" || got[ProviderAll] != "agent:2.6.3-cc2.1.340-cx0.174.0" || got[ProviderCodex] != "agent-codex:2.6.3" {
		t.Fatalf("images = %v", got)
	}
	for _, build := range images.builds {
		if !strings.HasSuffix(build, " @anthropic-ai/claude-code@2.1.340") {
			t.Fatalf("build installed %q", build)
		}
	}
	status := u.Status()
	if status.LastResult != ResultUpdated || status.LastCheckAt == nil || len(status.RecentEvents) != 1 {
		t.Fatalf("status = %+v", status)
	}
	for _, cli := range status.CLIs {
		if cli.Name == "claude-code" && (cli.InUse[ProviderClaude] != "2.1.340" || cli.Release[ProviderClaude] != "2.1.337" || cli.Latest != "2.1.340") {
			t.Fatalf("claude status = %+v", cli)
		}
	}
	events, err := os.ReadFile(filepath.Join(u.opts.DataDir, eventsFileName))
	if err != nil || !strings.Contains(string(events), `"result":"updated"`) {
		t.Fatalf("event log = %s, %v", events, err)
	}
	// A second check with nothing new builds nothing.
	images.builds = nil
	if err := u.Check(context.Background()); err != nil || len(images.builds) != 0 || u.Status().LastResult != ResultCurrent {
		t.Fatalf("second check: %v builds=%v status=%s", err, images.builds, u.Status().LastResult)
	}
}

func TestFailedBuildOrSmokeTestKeepsCurrentImages(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeImages, *fakeSource){
		"build":    func(f *fakeImages, _ *fakeSource) { f.buildErr = errors.New("npm ERR! network") },
		"smoke":    func(f *fakeImages, _ *fakeSource) { f.smokeLie = "2.1.337" },
		"registry": func(_ *fakeImages, s *fakeSource) { s.err = errors.New("registry timeout") },
	} {
		t.Run(name, func(t *testing.T) {
			images, target := newFakeImages(), newFakeTarget()
			source := &fakeSource{latest: map[string]string{"claude-code": "2.1.340", "codex": "0.175.0"}}
			breakIt(images, source)
			u := newTestUpdater(t, images, target, source, Options{})
			if err := u.Check(context.Background()); err == nil {
				t.Fatal("check succeeded")
			}
			if got := target.ProviderImages(); got[ProviderAll] != "agent:2.6.3" || got[ProviderClaude] != "agent-claude:2.6.3" || got[ProviderCodex] != "agent-codex:2.6.3" {
				t.Fatalf("images moved after a failure: %v", got)
			}
			status := u.Status()
			if status.LastResult != ResultFailed || status.LastError == "" {
				t.Fatalf("status = %+v", status)
			}
			if auto, _ := images.ListAuto(context.Background()); len(auto) != 0 {
				t.Fatalf("failed overlays left behind: %v", auto)
			}
		})
	}
}

func TestPinsStopUpdates(t *testing.T) {
	t.Run("global", func(t *testing.T) {
		images, target := newFakeImages(), newFakeTarget()
		source := &fakeSource{latest: map[string]string{"claude-code": "9.0.0", "codex": "9.0.0"}}
		images.add("agent-claude:2.6.3-cc2.1.300", "sha256:old", map[string]string{LabelAuto: "true", LabelBase: "agent-claude:2.6.3"}, nil)
		u := New(target, images, source, Options{DataDir: t.TempDir(), Logf: t.Logf, PruneGrace: -1})
		if err := u.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		u.Run(context.Background()) // returns at once after reading release versions
		if len(source.calls) != 0 || len(images.builds) != 0 {
			t.Fatalf("pinned daemon checked %v / built %v", source.calls, images.builds)
		}
		if len(images.removed) != 1 || images.removed[0] != "agent-claude:2.6.3-cc2.1.300" {
			t.Fatalf("overlay from before the pin not pruned: %v", images.removed)
		}
		status := u.Status()
		if status.AutoUpdate || status.LastResult != ResultDisabled || !status.CLIs[0].Pinned || status.CLIs[0].InUse[ProviderClaude] != "2.1.337" {
			t.Fatalf("status = %+v", status)
		}
	})
	t.Run("per CLI", func(t *testing.T) {
		images, target := newFakeImages(), newFakeTarget()
		source := &fakeSource{latest: map[string]string{"codex": "0.175.0"}}
		u := newTestUpdater(t, images, target, source, Options{Pinned: map[string]bool{"claude-code": true}})
		if err := u.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(source.calls) != 1 || source.calls[0] != "codex" {
			t.Fatalf("registry calls = %v", source.calls)
		}
		got := target.ProviderImages()
		if got[ProviderClaude] != "agent-claude:2.6.3" || got[ProviderCodex] != "agent-codex:2.6.3-cx0.175.0" {
			t.Fatalf("images = %v", got)
		}
	})
}

func TestPruneKeepsImagesThatSessionsUse(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.338", "codex": "0.174.0"}}
	sessionRefs := map[string]bool{}
	u := newTestUpdater(t, images, target, source, Options{SessionImages: func(context.Context) (map[string]bool, error) { return sessionRefs, nil }})
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A running container uses the claude overlay; an unfinished session
	// recorded the all-in-one overlay.
	images.containers["agent-claude:2.6.3-cc2.1.338"] = true
	sessionRefs["agent:2.6.3-cc2.1.338-cx0.174.0"] = true
	source.latest["claude-code"] = "2.1.339"
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := target.ProviderImages()[ProviderClaude]; got != "agent-claude:2.6.3-cc2.1.339" {
		t.Fatalf("new sessions use %s", got)
	}
	if len(images.removed) != 0 {
		t.Fatalf("removed images still in use: %v", images.removed)
	}
	// Once the sessions finish, the next cycle prunes the old overlays.
	delete(images.containers, "agent-claude:2.6.3-cc2.1.338")
	delete(sessionRefs, "agent:2.6.3-cc2.1.338-cx0.174.0")
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(images.removed) != 2 {
		t.Fatalf("pruned = %v", images.removed)
	}
	for _, ref := range images.removed {
		if strings.Contains(ref, "2.1.339") {
			t.Fatalf("pruned an active image %s", ref)
		}
	}
}

func TestRestoreReappliesOnlyValidOverlays(t *testing.T) {
	dataDir := t.TempDir()
	images, target := newFakeImages(), newFakeTarget()
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.340", "codex": "0.175.0"}}
	first := newTestUpdater(t, images, target, source, Options{DataDir: dataDir})
	if err := first.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	updated := target.ProviderImages()

	// Same release images: a restart restores every overlay.
	restarted := newFakeTarget()
	if err := newTestUpdater(t, images, restarted, source, Options{DataDir: dataDir}).Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.ProviderImages(); got[ProviderAll] != updated[ProviderAll] || got[ProviderCodex] != updated[ProviderCodex] {
		t.Fatalf("restored %v, want %v", got, updated)
	}

	// Pinning claude-code after the fact drops overlays that installed it.
	pinned := newFakeTarget()
	err := newTestUpdater(t, images, pinned, source, Options{DataDir: dataDir, Pinned: map[string]bool{"claude-code": true}}).Restore(context.Background())
	if err == nil || pinned.ProviderImages()[ProviderClaude] != "agent-claude:2.6.3" || pinned.ProviderImages()[ProviderCodex] != updated[ProviderCodex] {
		t.Fatalf("pinned restore = %v (%v)", pinned.ProviderImages(), err)
	}

	// A new release image (daemon upgrade) invalidates every overlay.
	images.images["agent-codex:2.6.3"] = ImageInfo{Ref: "agent-codex:2.6.3", ID: "sha256:codex-next"}
	upgraded := newFakeTarget()
	_ = newTestUpdater(t, images, upgraded, source, Options{DataDir: dataDir}).Restore(context.Background())
	if got := upgraded.ProviderImages()[ProviderCodex]; got != "agent-codex:2.6.3" {
		t.Fatalf("overlay from an older release restored: %s", got)
	}
}

func TestRunChecksOnTheInterval(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.337", "codex": "0.174.0"}}
	u := newTestUpdater(t, images, target, source, Options{StartDelay: time.Millisecond, Interval: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u.runMu.Lock()
		calls := len(source.calls)
		u.runMu.Unlock()
		if calls >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d registry calls", calls)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if status := u.Status(); status.NextCheckAt == nil || status.LastResult != ResultCurrent {
		t.Fatalf("status = %+v", status)
	}
}

func TestOneProviderFailingDoesNotBlockTheOthers(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	images.failTag = "agent-claude:"
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.340", "codex": "0.175.0"}}
	u := newTestUpdater(t, images, target, source, Options{})
	if err := u.Check(context.Background()); err == nil {
		t.Fatal("partial failure not reported")
	}
	got := target.ProviderImages()
	if got[ProviderClaude] != "agent-claude:2.6.3" || got[ProviderCodex] != "agent-codex:2.6.3-cx0.175.0" || got[ProviderAll] != "agent:2.6.3-cc2.1.340-cx0.175.0" {
		t.Fatalf("images = %v", got)
	}
	if status := u.Status(); status.LastResult != ResultPartial || !strings.Contains(status.LastError, "agent-claude") {
		t.Fatalf("status = %s %q", status.LastResult, status.LastError)
	}
}

func TestFailedRebuildNeverTouchesTheActiveImage(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	// The active overlay's labels are unreadable, so the updater rebuilds the
	// same tag; the attempt fails.
	images.add("agent-codex:2.6.3-cx0.175.0", "sha256:active", map[string]string{LabelAuto: "true", LabelBase: "agent-codex:2.6.3"}, map[string]string{"codex": "0.175.0"})
	_ = target.SetProviderImages(map[string]string{ProviderCodex: "agent-codex:2.6.3-cx0.175.0"})
	images.buildErr = errors.New("npm ERR! network")
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.337", "codex": "0.175.0"}}
	u := newTestUpdater(t, images, target, source, Options{})
	u.state.Active = map[string]string{ProviderCodex: "agent-codex:2.6.3-cx0.175.0"}
	if err := u.Check(context.Background()); err == nil {
		t.Fatal("failed rebuild not reported")
	}
	if _, err := images.Inspect(context.Background(), "agent-codex:2.6.3-cx0.175.0"); err != nil || target.ProviderImages()[ProviderCodex] != "agent-codex:2.6.3-cx0.175.0" {
		t.Fatalf("active image lost: %v, images %v", err, target.ProviderImages())
	}
}

func TestPruneWaitsOutTheGracePeriodAndStaysInItsRepositories(t *testing.T) {
	images, target := newFakeImages(), newFakeTarget()
	clock := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	images.add("other-daemon:1.0.0-cc2.1.340", "sha256:other", map[string]string{LabelAuto: "true", LabelBase: "other-daemon:1.0.0"}, nil)
	source := &fakeSource{latest: map[string]string{"claude-code": "2.1.338", "codex": "0.174.0"}}
	u := newTestUpdater(t, images, target, source, Options{PruneGrace: time.Hour, Now: func() time.Time { return clock }})
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	source.latest["claude-code"] = "2.1.339"
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(images.removed) != 0 {
		t.Fatalf("pruned inside the grace period: %v", images.removed)
	}
	clock = clock.Add(2 * time.Hour)
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(images.removed) != 2 {
		t.Fatalf("pruned after the grace period: %v", images.removed)
	}
	for _, ref := range images.removed {
		if strings.HasPrefix(ref, "other-daemon") || strings.Contains(ref, "2.1.339") {
			t.Fatalf("pruned %s", ref)
		}
	}
}
