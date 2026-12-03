package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/llm"
)

// loadModelsFile reads a models.json, returning the decoded file and warnings
// for anything questionable in it. A missing, empty or comment-only file
// returns the zero value without error.
//
// Line comments and trailing commas are accepted, so an existing configuration
// loads unchanged. A syntax error names the line and column it is on.
func loadModelsFile(path string) (llm.File, []string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return llm.File{}, nil, nil
	} else if err != nil {
		return llm.File{}, nil, err
	}
	data, err := config.RelaxedObject(path, raw)
	if err != nil {
		return llm.File{}, nil, err
	} else if data == nil {
		return llm.File{}, nil, nil // blank or comment-only content behaves as an absent file
	}

	var f llm.File
	if err = json.Unmarshal(data, &f); err != nil {
		return llm.File{}, nil, config.JSONError(path, raw, err)
	}

	unknown, err := config.UnknownKeys(data, f)
	if err != nil {
		return llm.File{}, nil, config.JSONError(path, raw, err)
	}
	warnings := make([]string, 0, len(unknown))
	for _, k := range unknown {
		warnings = append(warnings, fmt.Sprintf("%s: unrecognized key %q", path, k))
	}
	// encoding/json keeps the last of a repeated key, so the earlier one looks applied and is not
	for _, k := range config.DuplicateKeys(data) {
		warnings = append(warnings, fmt.Sprintf("%s: duplicate key %q, the last one wins", path, k))
	}
	// a permissive mode on a file holding a literal key is worth a warning
	if slices.ContainsFunc(bulk.MapValuesSlice(f.Providers), func(p llm.ProviderConfig) bool { return p.APIKey != "" }) {
		if w := config.CheckSecretPerms(path); w != "" {
			warnings = append(warnings, w)
		}
	}
	return f, warnings, nil
}

// loadUserModelsFile reads the models.json in the configuration directory.
func loadUserModelsFile() (llm.File, []string, error) {
	path, err := config.UserPath(config.ModelsFileName)
	if err != nil {
		return llm.File{}, nil, err
	}
	return loadModelsFile(path)
}

// saveUserModelsFile writes the models file to the configuration directory.
func saveUserModelsFile(f llm.File) ([]string, error) {
	path, err := config.UserPath(config.ModelsFileName)
	if err != nil {
		return nil, err
	}
	return saveModelsFile(path, f)
}

// saveModelsFile writes the overlay of f over the existing file at path under
// the save lock, atomically and with secret permissions since the file may
// hold a literal key.
//
// f overlays the existing file: fields the File schema declares follow f, and
// unrecognized keys anywhere in the current contents survive the rewrite. The
// returned warnings report content a landed save dropped, such as // comments;
// an error means nothing was written, so no warnings ride one.
func saveModelsFile(path string, f llm.File) ([]string, error) {
	over, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}

	release := config.LockSave()
	defer release()

	raw, droppedComments, err := config.ReadForSave(path)
	if err != nil {
		return nil, err
	}

	out, err := config.OverlayJSON(raw, over, llm.File{})
	if err != nil {
		return nil, config.JSONError(path, raw, err)
	}
	if err = config.WriteFileAtomic(path, out, config.SecretPerm); err != nil {
		return nil, err
	}

	var warns []string
	if droppedComments {
		warns = append(warns, path+" has comments; saving removed them")
	}
	return warns, nil
}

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

// wireModelsFiles points the setup wizard's file seams at the implementations
// above. The wizard is the only writer, and registryFor precedes every path
// that can open it.
func wireModelsFiles() {
	command.LoadUserFile = loadUserModelsFile
	command.SaveUserFile = saveUserModelsFile
	command.LoadUserCache = loadUserModelsCache
	command.SaveUserCache = saveUserModelsCache
}
