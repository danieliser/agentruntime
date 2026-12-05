package runtime

import (
	"fmt"
	"sort"
	"strings"
)

// Provider image keys follow docker/Dockerfile.agent's AGENTD_PROVIDER values.
const (
	ProviderImageAll    = "all"
	ProviderImageCodex  = "codex"
	ProviderImageClaude = "claude"
)

// BaseProviderImages returns the release images the runtime was configured
// with, keyed by provider recipe. They never change while the daemon runs.
func (r *DockerRuntime) BaseProviderImages() map[string]string {
	if r.baseImages != nil {
		return copyImages(r.baseImages)
	}
	return providerImagesOf(r.imageConfig())
}

// ProviderImages returns the images new sessions currently start from.
func (r *DockerRuntime) ProviderImages() map[string]string {
	return providerImagesOf(r.imageConfig())
}

// SetProviderImages points new sessions at different images for the given
// provider recipes. An empty value restores the release image. Sessions that
// already started keep the image recorded at spawn time: running containers are
// never touched, and durable generations carry their own image reference.
func (r *DockerRuntime) SetProviderImages(images map[string]string) error {
	base := r.BaseProviderImages()
	for provider, image := range images {
		if _, ok := base[provider]; !ok {
			return fmt.Errorf("unknown provider image %q", provider)
		}
		if strings.ContainsAny(image, " \t\r\n") {
			return fmt.Errorf("invalid image reference for %s", provider)
		}
	}
	r.imagesMu.Lock()
	defer r.imagesMu.Unlock()
	for provider, image := range images {
		if image == "" {
			image = base[provider]
		}
		switch provider {
		case ProviderImageAll:
			r.cfg.Image = image
		case ProviderImageCodex:
			r.cfg.CodexImage = image
		case ProviderImageClaude:
			r.cfg.ClaudeImage = image
		}
	}
	return nil
}

// imageConfig snapshots the configuration with the current provider images.
func (r *DockerRuntime) imageConfig() DockerConfig {
	r.imagesMu.RLock()
	defer r.imagesMu.RUnlock()
	return r.cfg
}

func providerImagesOf(cfg DockerConfig) map[string]string {
	images := map[string]string{}
	if cfg.Image != "" {
		images[ProviderImageAll] = cfg.Image
	}
	if cfg.CodexImage != "" {
		images[ProviderImageCodex] = cfg.CodexImage
	}
	if cfg.ClaudeImage != "" {
		images[ProviderImageClaude] = cfg.ClaudeImage
	}
	return images
}

func copyImages(images map[string]string) map[string]string {
	out := make(map[string]string, len(images))
	for key, value := range images {
		out[key] = value
	}
	return out
}

// SortedProviders returns provider keys in a stable order.
func SortedProviders(images map[string]string) []string {
	keys := make([]string, 0, len(images))
	for key := range images {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
