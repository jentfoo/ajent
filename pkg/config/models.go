package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"

	llmconfig "github.com/jentfoo/ajent/llm/config"
)

// ModelThresholds carries per-model compaction triggers lifted from models.json,
// keyed by "provider/id". The SDK schema does not hold the key: it is harness
// policy, so the loader lifts it before the registry ever sees the file.
type ModelThresholds map[string]float64

// Models is one models.json read: the file the registry builds over, plus the
// ajent-only keys lifted out of it.
type Models struct {
	File       llmconfig.File
	Thresholds ModelThresholds // empty when no model declares compactThreshold
}

// harnessModelPath is the tail of the dotted location of the one models.json
// key pkg/config owns without declaring it in the llm schema; the provider name
// prefixes it. UnknownKeys walks with llm config types and would flag it otherwise.
const harnessModelPath = "models[].compactthreshold"

// liftThresholds shadow-decodes the per-model compactThreshold entries out of a
// models.json body. Values are keyed by provider name plus model id, the shape
// llm.Model.Key reports back at resolution time.
func liftThresholds(data []byte) (ModelThresholds, error) {
	var shadow struct {
		Providers map[string]struct {
			Models []struct {
				ID               string   `json:"id"`
				CompactThreshold *float64 `json:"compactThreshold,omitempty"`
			} `json:"models,omitempty"`
		} `json:"providers,omitempty"`
	}
	if err := json.Unmarshal(data, &shadow); err != nil {
		return nil, err
	}
	var out ModelThresholds
	for name, p := range shadow.Providers {
		for _, m := range p.Models {
			if m.CompactThreshold == nil || m.ID == "" {
				continue
			}
			if out == nil {
				out = ModelThresholds{}
			}
			out[name+"/"+m.ID] = *m.CompactThreshold
		}
	}
	return out, nil
}

// LoadModelsFile reads a models.json, returning the decoded file and warnings
// for anything questionable in it. A missing, empty or comment-only file
// returns the zero value without error.
//
// Line comments and trailing commas are accepted, so an existing configuration
// loads unchanged. A syntax error names the line and column it is on.
func LoadModelsFile(path string) (Models, []string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Models{}, nil, nil
	} else if err != nil {
		return Models{}, nil, err
	}
	data, err := RelaxedObject(path, raw)
	if err != nil {
		return Models{}, nil, err
	} else if data == nil {
		return Models{}, nil, nil // blank or comment-only content behaves as an absent file
	}

	var f llmconfig.File
	if err = json.Unmarshal(data, &f); err != nil {
		return Models{}, nil, JSONError(path, raw, err)
	}
	thresholds, err := liftThresholds(data)
	if err != nil {
		return Models{}, nil, JSONError(path, raw, err)
	}

	unknown, err := UnknownKeys(data, f)
	if err != nil {
		return Models{}, nil, JSONError(path, raw, err)
	}
	warnings := make([]string, 0, len(unknown))
	for _, k := range unknown {
		if p := strings.ToLower(k); strings.HasSuffix(p, "."+harnessModelPath) { // lifted above, so known to ajent
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s: unrecognized key %q", path, k))
	}
	// encoding/json keeps the last of a repeated key, so the earlier one looks applied and is not
	for _, k := range DuplicateKeys(data) {
		warnings = append(warnings, fmt.Sprintf("%s: duplicate key %q, the last one wins", path, k))
	}
	// a permissive mode on a file holding a literal key is worth a warning
	if slices.ContainsFunc(bulk.MapValuesSlice(f.Providers), func(p llmconfig.ProviderConfig) bool { return p.APIKey != "" }) {
		if w := CheckSecretPerms(path); w != "" {
			warnings = append(warnings, w)
		}
	}
	return Models{File: f, Thresholds: thresholds}, warnings, nil
}

// LoadUserModelsFile reads the models.json in the configuration directory.
func LoadUserModelsFile() (Models, []string, error) {
	path, err := UserPath(ModelsFileName)
	if err != nil {
		return Models{}, nil, err
	}
	return LoadModelsFile(path)
}

// SaveUserModelsFile writes the models file in the configuration directory.
func SaveUserModelsFile(f llmconfig.File) ([]string, error) {
	path, err := UserPath(ModelsFileName)
	if err != nil {
		return nil, err
	}
	return SaveModelsFile(path, f)
}

// SaveModelsFile writes the overlay of f over the existing file at path under
// the save lock, atomically and with secret permissions since the file may
// hold a literal key.
//
// f overlays the existing file: fields the File schema declares follow f, and
// unrecognized keys anywhere in the current contents survive the rewrite. The
// returned warnings report content a landed save dropped, such as // comments;
// an error means nothing was written, so no warnings ride one.
func SaveModelsFile(path string, f llmconfig.File) ([]string, error) {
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

	out, err := OverlayJSON(raw, over, llmconfig.File{})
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
