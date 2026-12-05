package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PurgeSessionState removes a terminal session's labeled containers, its
// per-launch materialization and policy objects, and its provider-state
// volume (agentruntime-vol-<id>) unless keepVolume is set. Names come from
// the session ID and AgentD's own labels, never from caller-supplied paths.
func (r *DockerRuntime) PurgeSessionState(ctx context.Context, sessionID string, keepVolume, dryRun bool) (SessionPurgeReport, error) {
	var report SessionPurgeReport
	if !safeRuntimeSessionID(sessionID) {
		return report, fmt.Errorf("purge session state: unsafe session ID")
	}
	output, err := dockerOutputHost(ctx, r.cfg.Host, "ps", "-aq", "--no-trunc", "--filter", fmt.Sprintf("label=%s=%s", dockerSessionLabelKey, sessionID))
	if err != nil {
		return report, fmt.Errorf("list session containers: %w", err)
	}
	report.Containers = strings.Fields(output)
	volume := dockerVolumeName(sessionID)
	volumeOwned := false
	if labels, err := dockerOutputHost(ctx, r.cfg.Host, "volume", "inspect", "--format", "{{json .Labels}}", volume); err == nil {
		volumeOwned = agentdVolumeLabels(labels, sessionID)
	} else if !dockerVolumeMissing(err) {
		return report, fmt.Errorf("inspect provider-state volume: %w", err)
	}
	if volumeOwned && !keepVolume {
		report.Volumes = []string{volume}
	}
	if dryRun {
		return report, nil
	}
	var errs []error
	for _, containerID := range report.Containers {
		if _, err := dockerOutputHost(ctx, r.cfg.Host, "rm", "-f", "-v", containerID); err != nil && !dockerObjectMissing(err) {
			errs = append(errs, fmt.Errorf("remove session container %q: %w", containerID, err))
		}
	}
	for _, name := range report.Volumes {
		if _, err := dockerOutputHost(ctx, r.cfg.Host, "volume", "rm", name); err != nil && !dockerVolumeMissing(err) {
			errs = append(errs, fmt.Errorf("remove provider-state volume %q: %w", name, err))
		}
	}
	errs = append(errs, r.removeSessionMaterialization(sessionID)...)
	if err := r.manager().ReleasePolicySession(ctx, sessionID); err != nil {
		errs = append(errs, err)
	}
	return report, errors.Join(errs...)
}

// agentdVolumeLabels reports whether a volume's labels show AgentD made it for
// this session: a session volume or a portable-resume import.
func agentdVolumeLabels(inspected, sessionID string) bool {
	var labels map[string]string
	if json.Unmarshal([]byte(strings.TrimSpace(inspected)), &labels) != nil {
		return false
	}
	return labels["agentruntime.session_id"] == sessionID || labels["agentruntime.portable_state"] == "true"
}

func dockerVolumeMissing(err error) bool {
	return dockerObjectMissing(err) || (err != nil && strings.Contains(strings.ToLower(err.Error()), "no such volume"))
}
