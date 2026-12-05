package cliupdate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Check results.
const (
	ResultNever    = "never"
	ResultDisabled = "disabled"
	ResultCurrent  = "current"
	ResultUpdated  = "updated"
	ResultFailed   = "failed"
	// ResultPartial means some providers updated and others failed.
	ResultPartial = "partial"
	ResultPruned  = "pruned"
)

const (
	stateFileName  = "cli-updates.json"
	eventsFileName = "cli-updates.jsonl"
	recentEvents   = 20
)

// Change records one provider image switch.
type Change struct {
	Provider string            `json:"provider,omitempty"`
	From     string            `json:"from,omitempty"`
	To       string            `json:"to,omitempty"`
	Versions map[string]string `json:"versions,omitempty"`
}

// Event is one logged update outcome.
type Event struct {
	At      time.Time `json:"at"`
	Result  string    `json:"result"`
	Changes []Change  `json:"changes,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// state is persisted in {dataDir}/cli-updates.json.
type state struct {
	Active       map[string]string            `json:"active,omitempty"`
	BaseVersions map[string]map[string]string `json:"base_versions,omitempty"`
	// Versions maps an image reference to the CLI versions it carries.
	Versions    map[string]map[string]string `json:"versions,omitempty"`
	Latest      map[string]string            `json:"latest,omitempty"`
	LastCheckAt *time.Time                   `json:"last_check_at,omitempty"`
	LastResult  string                       `json:"last_result,omitempty"`
	LastError   string                       `json:"last_error,omitempty"`
	Recent      []Event                      `json:"recent_events,omitempty"`
	// Retired records when an overlay stopped being active or was first seen
	// unused, which starts its prune grace period.
	Retired map[string]time.Time `json:"retired,omitempty"`
}

func loadState(dataDir string) state {
	s := state{LastResult: ResultNever}
	if dataDir == "" {
		return s
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, stateFileName))
	if err != nil {
		return s
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return state{LastResult: ResultNever}
	}
	if s.LastResult == "" {
		s.LastResult = ResultNever
	}
	return s
}

func (u *Updater) persist() {
	if u.opts.DataDir == "" {
		return
	}
	u.mu.Lock()
	raw, err := json.MarshalIndent(u.state, "", "  ")
	u.mu.Unlock()
	if err != nil {
		return
	}
	path := filepath.Join(u.opts.DataDir, stateFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		u.opts.Logf("cli update: save state: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		u.opts.Logf("cli update: save state: %v", err)
	}
}

// record keeps an event in the status and appends it to cli-updates.jsonl.
func (u *Updater) record(event Event) {
	u.mu.Lock()
	u.state.Recent = append(u.state.Recent, event)
	if len(u.state.Recent) > recentEvents {
		u.state.Recent = u.state.Recent[len(u.state.Recent)-recentEvents:]
	}
	u.mu.Unlock()
	if u.opts.DataDir == "" {
		return
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(u.opts.DataDir, eventsFileName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		u.opts.Logf("cli update: record event: %v", err)
		return
	}
	defer file.Close()
	_, _ = file.Write(append(raw, '\n'))
}

// Status is the updater's public view, served in capabilities.
type Status struct {
	AutoUpdate   bool              `json:"auto_update"`
	Pinned       []string          `json:"pinned"`
	Interval     string            `json:"interval"`
	Checking     bool              `json:"checking"`
	LastCheckAt  *time.Time        `json:"last_check_at,omitempty"`
	NextCheckAt  *time.Time        `json:"next_check_at,omitempty"`
	LastResult   string            `json:"last_result"`
	LastError    string            `json:"last_error,omitempty"`
	Images       map[string]string `json:"images"`
	CLIs         []CLIStatus       `json:"clis"`
	RecentEvents []Event           `json:"recent_events,omitempty"`
}

// CLIStatus reports one CLI's versions.
type CLIStatus struct {
	Name      string `json:"name"`
	Package   string `json:"package,omitempty"`
	Supported bool   `json:"supported"`
	Pinned    bool   `json:"pinned"`
	// InUse maps provider image → the version new sessions get.
	InUse map[string]string `json:"in_use,omitempty"`
	// Release maps provider image → the Dockerfile-pinned version.
	Release map[string]string `json:"release,omitempty"`
	Latest  string            `json:"latest,omitempty"`
	Note    string            `json:"note,omitempty"`
}

// Status returns a snapshot for capabilities.
func (u *Updater) Status() Status {
	images := u.target.ProviderImages()
	bases := u.target.BaseProviderImages()
	u.mu.Lock()
	defer u.mu.Unlock()
	status := Status{
		AutoUpdate: u.opts.AutoUpdate, Interval: u.opts.Interval.String(), Checking: u.busy,
		LastCheckAt: u.state.LastCheckAt, LastResult: u.state.LastResult, LastError: u.state.LastError,
		Images: images, Pinned: []string{},
	}
	if !u.next.IsZero() && u.opts.AutoUpdate {
		next := u.next.UTC()
		status.NextCheckAt = &next
	}
	for _, name := range sortedKeys(u.opts.Pinned) {
		status.Pinned = append(status.Pinned, name)
	}
	status.RecentEvents = append([]Event(nil), u.state.Recent...)
	for _, cli := range u.opts.CLIs {
		entry := CLIStatus{Name: cli.Name, Package: cli.Package, Supported: cli.Supported, Pinned: !u.opts.AutoUpdate || u.opts.Pinned[cli.Name], Latest: u.state.Latest[cli.Name], Note: cli.Note}
		for _, provider := range cli.Providers {
			if release := u.state.Versions[bases[provider]][cli.Name]; release != "" {
				if entry.Release == nil {
					entry.Release = map[string]string{}
				}
				entry.Release[provider] = release
			}
			if inUse := u.state.Versions[images[provider]][cli.Name]; inUse != "" {
				if entry.InUse == nil {
					entry.InUse = map[string]string{}
				}
				entry.InUse[provider] = inUse
			}
		}
		status.CLIs = append(status.CLIs, entry)
	}
	return status
}

// rememberVersions records the CLI versions an image carries and forgets
// images that are neither release images nor active.
func (u *Updater) rememberVersions(ref string, versions map[string]string) {
	keep := map[string]bool{}
	for _, image := range u.target.BaseProviderImages() {
		keep[image] = true
	}
	for _, image := range u.target.ProviderImages() {
		keep[image] = true
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state.Versions == nil {
		u.state.Versions = map[string]map[string]string{}
	}
	if ref != "" {
		u.state.Versions[ref] = copyMap(versions)
		keep[ref] = true
	}
	for image := range u.state.Versions {
		if !keep[image] {
			delete(u.state.Versions, image)
		}
	}
}
