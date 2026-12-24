package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/go-analyze/bulk"

	llmconfig "github.com/jentfoo/ajent/llm/config"
)

// ModelsFile is ajent's models.json schema: the llm schema plus the keys ajent
// owns, each added on a type that embeds its llm counterpart. Never redeclare
// a key the embedded type declares at the same depth.
type ModelsFile struct {
	llmconfig.File
	Providers map[string]ProviderEntry `json:"providers"`
}

// ProviderEntry is one provider. Models shadows the embedded field, so a list
// built on the embedded one is dropped at marshal.
type ProviderEntry struct {
	llmconfig.ProviderConfig
	Models []ModelEntry `json:"models,omitempty"`
}

// ModelEntry is one model. CompactThreshold, a fraction of the window or an
// absolute token count, is harness policy the llm schema does not hold.
type ModelEntry struct {
	llmconfig.ModelConfig
	CompactThreshold *float64 `json:"compactThreshold,omitempty"`
}

// ModelThresholds carries per-model compaction triggers, keyed by "provider/id".
type ModelThresholds map[string]float64

// LLM returns the registry's view of f: the embedded schema alone. An absent
// provider map stays absent.
func (f ModelsFile) LLM() llmconfig.File {
	out := f.File
	if f.Providers == nil {
		return out
	}
	out.Providers = make(map[string]llmconfig.ProviderConfig, len(f.Providers))
	for name, p := range f.Providers {
		out.Providers[name] = p.llm()
	}
	return out
}

// Thresholds returns the compaction triggers f declares, excluding a literal 0
// and an empty id, so the configured default wins over either.
func (f ModelsFile) Thresholds() ModelThresholds {
	var out ModelThresholds
	for name, p := range f.Providers {
		for _, m := range p.Models {
			if m.CompactThreshold == nil || *m.CompactThreshold <= 0 || m.ID == "" {
				continue
			}
			if out == nil {
				out = ModelThresholds{}
			}
			out[name+"/"+m.ID] = *m.CompactThreshold
		}
	}
	return out
}

func (p ProviderEntry) llm() llmconfig.ProviderConfig {
	out := p.ProviderConfig
	out.Models = nil
	if p.Models != nil {
		out.Models = make([]llmconfig.ModelConfig, len(p.Models))
		for i, m := range p.Models {
			out.Models[i] = m.ModelConfig
		}
	}
	return out
}

// LoadModelsFile reads a models.json, returning the decoded file and warnings
// for anything questionable in it. A missing, empty or comment-only file
// returns the zero value without error.
//
// Line comments and trailing commas are accepted, so an existing configuration
// loads unchanged. A syntax error names the line and column it is on.
func LoadModelsFile(path string) (ModelsFile, []string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ModelsFile{}, nil, nil
	} else if err != nil {
		return ModelsFile{}, nil, err
	}
	data, err := RelaxedObject(path, raw)
	if err != nil {
		return ModelsFile{}, nil, err
	} else if data == nil {
		return ModelsFile{}, nil, nil // blank or comment-only content behaves as an absent file
	}

	var f ModelsFile
	if err = json.Unmarshal(data, &f); err != nil {
		return ModelsFile{}, nil, JSONError(path, raw, err)
	}
	unknown, err := UnknownKeys(data, f)
	if err != nil {
		return ModelsFile{}, nil, JSONError(path, raw, err)
	}
	warnings := make([]string, 0, len(unknown))
	for _, k := range unknown {
		warnings = append(warnings, fmt.Sprintf("%s: unrecognized key %q", path, k))
	}
	// encoding/json keeps the last of a repeated key, so the earlier one looks applied and is not
	for _, k := range DuplicateKeys(data) {
		warnings = append(warnings, fmt.Sprintf("%s: duplicate key %q, the last one wins", path, k))
	}
	// a permissive mode on a file holding a literal key is worth a warning
	if slices.ContainsFunc(bulk.MapValuesSlice(f.Providers), func(p ProviderEntry) bool { return p.APIKey != "" }) {
		if w := CheckSecretPerms(path); w != "" {
			warnings = append(warnings, w)
		}
	}
	return f, warnings, nil
}

// LoadUserModelsFile reads the models.json in the configuration directory.
func LoadUserModelsFile() (ModelsFile, []string, error) {
	path, err := UserPath(ModelsFileName)
	if err != nil {
		return ModelsFile{}, nil, err
	}
	return LoadModelsFile(path)
}

// SaveUserModelsFile writes the models file in the configuration directory.
func SaveUserModelsFile(f ModelsFile) ([]string, error) {
	path, err := UserPath(ModelsFileName)
	if err != nil {
		return nil, err
	}
	return SaveModelsFile(path, f)
}

// SaveModelsFile overlays f on the file at path, atomically, with secret
// permissions and under the save lock. Fields ModelsFile declares follow f,
// unrecognized keys survive, and the returned warnings report what a landed
// save dropped. An error means nothing was written.
func SaveModelsFile(path string, f ModelsFile) ([]string, error) {
	over, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}

	release := LockSave()
	defer release()

	raw, droppedComments, err := ReadForSave(path)
	if err != nil {
		return nil, err
	}

	out, err := OverlayJSON(raw, over, ModelsFile{})
	if err != nil {
		return nil, JSONError(path, raw, err)
	}
	if err = WriteFileAtomic(path, out, SecretPerm); err != nil {
		return nil, err
	}

	var warns []string
	if droppedComments {
		warns = append(warns, path+" has comments; saving removed them")
	}
	return warns, nil
}
