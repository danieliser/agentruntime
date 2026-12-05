package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/danieliser/agentruntime/pkg/mediaredact"
)

// sessionFiles lists the bundles exported from sessionID and its latest
// pointer. Bundles are matched by their own manifest, not by request input.
func (store *resumeStateStore) sessionFiles(sessionID string) []string {
	if store == nil || store.dir == "" || !safePortableSourceID(sessionID) {
		return nil
	}
	var paths []string
	entries, err := os.ReadDir(store.dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".agentstate")
		if !ok || !entry.Type().IsRegular() || !validResumeStateID(id) {
			continue
		}
		manifest, err := readBundleManifest(store.path(id))
		if err == nil && manifest.SourceSessionID == sessionID {
			paths = append(paths, store.path(id))
		}
	}
	pointer := filepath.Join(store.dir, "by-session", sessionID)
	if info, err := os.Lstat(pointer); err == nil && info.Mode().IsRegular() {
		paths = append(paths, pointer)
	}
	return paths
}

// readBundleManifest reads only a bundle's manifest entry. It does not verify
// the provider state; callers use it to find bundles, not to trust them.
func readBundleManifest(path string) (portableResumeManifest, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return portableResumeManifest{}, err
	}
	defer archive.Close()
	for _, file := range archive.File {
		if file.Name != portableManifestName {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return portableResumeManifest{}, err
		}
		defer reader.Close()
		var manifest portableResumeManifest
		if err := jsonDecodeLimited(reader, maxPortableManifestBytes, &manifest); err != nil {
			return portableResumeManifest{}, err
		}
		return manifest, nil
	}
	return portableResumeManifest{}, fmt.Errorf("bundle has no manifest")
}

// RedactMedia rewrites stored bundles whose provider state holds media, so
// each keeps provider-valid placeholders instead. A rewritten bundle gets a
// new content ID; latest pointers follow it and the old bundle is removed.
func (store *resumeStateStore) RedactMedia(ctx context.Context) (mediaredact.FileReport, error) {
	var report mediaredact.FileReport
	if store == nil || store.dir == "" {
		return report, nil
	}
	entries, err := os.ReadDir(store.dir)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	pointers := store.pointers()
	replaced := make(map[string]string)
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".agentstate")
		if !ok || !entry.Type().IsRegular() || !validResumeStateID(id) {
			continue
		}
		manifest, err := store.Manifest(id)
		if err != nil {
			return report, fmt.Errorf("verify resume state %s: %w", id, err)
		}
		probe, err := store.filterProviderState(id, io.Discard)
		if err != nil {
			return report, fmt.Errorf("scan resume state %s: %w", id, err)
		}
		report.FilesScanned++
		if probe.Payloads == 0 && probe.FilesRemoved == 0 {
			continue
		}
		newID, _, err := store.Export(ctx, manifest, func(_ context.Context, writer io.Writer) error {
			_, err := store.filterProviderState(id, writer)
			return err
		})
		if err != nil {
			return report, fmt.Errorf("rewrite resume state %s: %w", id, err)
		}
		report.FilesRewritten++
		report.Payloads += probe.Payloads
		report.BytesBefore += probe.BytesBefore
		report.BytesAfter += probe.BytesAfter
		if newID != id {
			replaced[id] = newID
			if err := os.Remove(store.path(id)); err != nil {
				return report, err
			}
		}
	}
	// Export points each source at the bundle it just wrote; restore every
	// pointer to the (rewritten) bundle it named before.
	for source, id := range pointers {
		if next, ok := replaced[id]; ok {
			id = next
		}
		if err := store.recordLatest(source, id); err != nil {
			return report, err
		}
	}
	return report, nil
}

func (store *resumeStateStore) pointers() map[string]string {
	pointers := make(map[string]string)
	dir := filepath.Join(store.dir, "by-session")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return pointers
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !safePortableSourceID(entry.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err == nil && validResumeStateID(strings.TrimSpace(string(raw))) {
			pointers[entry.Name()] = strings.TrimSpace(string(raw))
		}
	}
	return pointers
}

func (store *resumeStateStore) filterProviderState(id string, writer io.Writer) (mediaredact.FileReport, error) {
	archive, err := zip.OpenReader(store.path(id))
	if err != nil {
		return mediaredact.FileReport{}, err
	}
	defer archive.Close()
	for _, file := range archive.File {
		if file.Name != portableProviderStateName {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return mediaredact.FileReport{}, err
		}
		defer reader.Close()
		return mediaredact.FilterTar(writer, reader, mediaredact.ModeTranscript)
	}
	return mediaredact.FileReport{}, fmt.Errorf("bundle has no provider state")
}

func jsonDecodeLimited(reader io.Reader, limit int64, target any) error {
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return fmt.Errorf("manifest exceeds %d bytes", limit)
	}
	return json.Unmarshal(raw, target)
}
