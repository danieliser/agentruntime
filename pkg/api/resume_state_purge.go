package api

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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
