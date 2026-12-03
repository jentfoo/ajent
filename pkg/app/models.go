package app

import (
	"encoding/json"
	"os"

	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/sdk/llm"
)

// modelsCacheVersion stamps the cache envelope's schema, so a cache an older
// build wrote is discarded rather than decoded wrong.
const modelsCacheVersion = 1

// modelsCache is the on-disk envelope for discovery results.
type modelsCache struct {
	Version   int                       `json:"version"`
	Providers map[string]llm.CacheEntry `json:"providers"`
}

// loadModelsCache reads the discovery cache. A missing, unreadable or outdated
// cache yields nil, since it is only ever a hint.
func loadModelsCache(path string) map[string]llm.CacheEntry {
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
func saveModelsCache(path string, entries map[string]llm.CacheEntry) error {
	data, err := json.MarshalIndent(modelsCache{Version: modelsCacheVersion, Providers: entries}, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(path, data, config.SecretPerm)
}

// loadUserModelsCache reads the discovery cache from the cache directory.
func loadUserModelsCache() map[string]llm.CacheEntry {
	path, err := config.CachePath(config.ModelsFileName)
	if err != nil {
		return nil
	}
	return loadModelsCache(path)
}

// saveUserModelsCache writes the discovery cache to the cache directory.
func saveUserModelsCache(entries map[string]llm.CacheEntry) error {
	path, err := config.CachePath(config.ModelsFileName)
	if err != nil {
		return err
	}
	return saveModelsCache(path, entries)
}

// wireModelsFiles points the setup wizard's file seams at their
// implementations. The wizard is the only writer, and registryFor precedes
// every path that can open it.
func wireModelsFiles() {
	command.LoadUserFile = config.LoadUserModelsFile
	command.SaveUserFile = config.SaveUserModelsFile
	command.LoadUserCache = loadUserModelsCache
	command.SaveUserCache = saveUserModelsCache
}
