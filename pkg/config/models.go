package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/sdk/llm"
)

// LoadModelsFile reads a models.json, returning the decoded file and warnings
// for anything questionable in it. A missing, empty or comment-only file
// returns the zero value without error.
//
// Line comments and trailing commas are accepted, so an existing configuration
// loads unchanged. A syntax error names the line and column it is on.
func LoadModelsFile(path string) (llm.File, []string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return llm.File{}, nil, nil
	} else if err != nil {
		return llm.File{}, nil, err
	}
	data, err := RelaxedObject(path, raw)
	if err != nil {
		return llm.File{}, nil, err
	} else if data == nil {
		return llm.File{}, nil, nil // blank or comment-only content behaves as an absent file
	}

	var f llm.File
	if err = json.Unmarshal(data, &f); err != nil {
		return llm.File{}, nil, JSONError(path, raw, err)
	}

	unknown, err := UnknownKeys(data, f)
	if err != nil {
		return llm.File{}, nil, JSONError(path, raw, err)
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
	if slices.ContainsFunc(bulk.MapValuesSlice(f.Providers), func(p llm.ProviderConfig) bool { return p.APIKey != "" }) {
		if w := CheckSecretPerms(path); w != "" {
			warnings = append(warnings, w)
		}
	}
	return f, warnings, nil
}

// LoadUserModelsFile reads the models.json in the configuration directory.
func LoadUserModelsFile() (llm.File, []string, error) {
	path, err := UserPath(ModelsFileName)
	if err != nil {
		return llm.File{}, nil, err
	}
	return LoadModelsFile(path)
}

// SaveUserModelsFile writes the models file in the configuration directory.
func SaveUserModelsFile(f llm.File) ([]string, error) {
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
func SaveModelsFile(path string, f llm.File) ([]string, error) {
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

	out, err := OverlayJSON(raw, over, llm.File{})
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
