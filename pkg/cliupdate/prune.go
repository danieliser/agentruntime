package cliupdate

import (
	"context"
	"strings"
	"time"
)

// retireLocked starts an overlay's grace period. Callers hold u.mu.
func (u *Updater) retireLocked(ref string, at time.Time) {
	if u.state.Retired == nil {
		u.state.Retired = map[string]time.Time{}
	}
	if _, ok := u.state.Retired[ref]; !ok {
		u.state.Retired[ref] = at
	}
}

// prune removes overlays built on this daemon's release repositories that are
// not active, not used by any container or unfinished session, and have been
// unused for the grace period. The grace period covers a spawn that resolved
// an image just before a swap and has not created its container yet; the
// repository scope keeps other daemons' unrelated overlays out of reach. A
// failed lookup skips pruning for this cycle.
func (u *Updater) prune(ctx context.Context) {
	overlays, err := u.images.ListAuto(ctx)
	if err != nil || len(overlays) == 0 {
		return
	}
	keep := u.inUse(ctx)
	if keep == nil {
		return
	}
	for _, ref := range u.target.ProviderImages() {
		keep[ref] = true
	}
	repositories := map[string]bool{}
	for _, ref := range u.target.BaseProviderImages() {
		repositories[repository(ref)] = true
	}
	now := u.opts.Now().UTC()
	listed := map[string]bool{}
	for _, overlay := range overlays {
		listed[overlay.Ref] = true
		if keep[overlay.Ref] || keep[overlay.ID] {
			u.mu.Lock()
			delete(u.state.Retired, overlay.Ref)
			u.mu.Unlock()
			continue
		}
		info, err := u.images.Inspect(ctx, overlay.Ref)
		if err != nil || !repositories[repository(info.Labels[LabelBase])] {
			continue
		}
		u.mu.Lock()
		u.retireLocked(overlay.Ref, now)
		retired := u.state.Retired[overlay.Ref]
		u.mu.Unlock()
		if u.opts.PruneGrace > 0 && now.Sub(retired) < u.opts.PruneGrace {
			continue
		}
		if err := u.images.Remove(ctx, overlay.Ref); err != nil {
			u.opts.Logf("cli update: keep %s: %v", overlay.Ref, err)
			continue
		}
		u.mu.Lock()
		delete(u.state.Retired, overlay.Ref)
		u.mu.Unlock()
		u.opts.Logf("cli update: pruned unused image %s", overlay.Ref)
		u.record(Event{At: now, Result: ResultPruned, Changes: []Change{{From: overlay.Ref}}})
	}
	u.mu.Lock()
	for ref := range u.state.Retired {
		if !listed[ref] {
			delete(u.state.Retired, ref)
		}
	}
	u.mu.Unlock()
}

// inUse returns image references and IDs that must not be removed, or nil
// when that cannot be determined.
func (u *Updater) inUse(ctx context.Context) map[string]bool {
	used, err := u.images.ContainerImages(ctx)
	if err != nil {
		u.opts.Logf("cli update: skip pruning, cannot list containers: %v", err)
		return nil
	}
	if u.opts.SessionImages != nil {
		sessions, err := u.opts.SessionImages(ctx)
		if err != nil {
			u.opts.Logf("cli update: skip pruning, cannot list session images: %v", err)
			return nil
		}
		for ref := range sessions {
			used[ref] = true
		}
	}
	return used
}

// repository strips the tag from an image reference.
func repository(ref string) string {
	if slash, colon := strings.LastIndex(ref, "/"), strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon]
	}
	return ref
}
