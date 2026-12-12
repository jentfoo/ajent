package app

import (
	"context"
	"encoding/json"
	"os"

	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
)

// modelsCacheVersion stamps the cache envelope's schema, so a cache an older
// build wrote is discarded rather than decoded wrong.
const modelsCacheVersion = 1

// modelsCache is the on-disk envelope for discovery results.
type modelsCache struct {
	Version   int                             `json:"version"`
	Providers map[string]llmconfig.CacheEntry `json:"providers"`
}

// loadModelsCache reads the discovery cache. A missing, unreadable or outdated
// cache yields nil, since it is only ever a hint.
func loadModelsCache(path string) map[string]llmconfig.CacheEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var c modelsCache
	if err = json.Unmarshal(data, &c); err != nil || c.Version != modelsCacheVersion {
		return nil
	}
	return c.Providers
}

// saveModelsCache writes the discovery cache atomically.
func saveModelsCache(path string, entries map[string]llmconfig.CacheEntry) error {
	data, err := json.MarshalIndent(modelsCache{Version: modelsCacheVersion, Providers: entries}, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(path, data, config.SecretPerm)
}

// loadUserModelsCache reads the discovery cache from the cache directory.
func loadUserModelsCache() map[string]llmconfig.CacheEntry {
	path, err := config.CachePath(config.ModelsFileName)
	if err != nil {
		return nil
	}
	return loadModelsCache(path)
}

// saveUserModelsCache writes the discovery cache to the cache directory.
func saveUserModelsCache(entries map[string]llmconfig.CacheEntry) error {
	path, err := config.CachePath(config.ModelsFileName)
	if err != nil {
		return err
	}
	return saveModelsCache(path, entries)
}

// refreshModelCache runs one discovery pass against reg, bounded by
// DiscoverTimeout, and persists the resulting cache. Discovery warnings and
// save failures report through notify. It returns how many models were added.
func refreshModelCache(ctx context.Context, reg *registry.Registry, force bool, notify func(msg string, warn bool)) int {
	ctx, cancel := context.WithTimeout(ctx, registry.DiscoverTimeout)
	defer cancel()

	before := len(reg.Models())
	cache, warnings := reg.Refresh(ctx, registry.DiscoverOptions{Force: force})
	for _, w := range warnings {
		notify(w.String(), true)
	}
	if err := saveUserModelsCache(cache); err != nil {
		notify("could not save the model cache: "+err.Error(), true)
	}
	return len(reg.Models()) - before
}

// wireModelsFiles points the setup wizard's file seams at their
// implementations. The wizard is the only writer, and registryFor precedes
// every path that can open it.
func wireModelsFiles() {
	command.LoadUserFile = func() (llmconfig.File, []string, error) {
		loaded, warns, err := config.LoadUserModelsFile()
		return loaded.File, warns, err // the wizard merges and saves files; thresholds are load-side only
	}
	command.SaveUserFile = config.SaveUserModelsFile
	command.LoadUserCache = loadUserModelsCache
	command.SaveUserCache = saveUserModelsCache
}
