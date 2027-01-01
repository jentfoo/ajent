// Package modelbench holds the benchmark sets the /model-bench command evaluates
// candidate classifier models against, plus the harness that runs them: the
// prompt, the concurrent evaluation and the scored report. It imports only llm
// and strutil, so a front end wires it onto any provider cache without the session.
package modelbench

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

//go:embed dataset-tool-classify.jsonl
var toolClassifyFS embed.FS

// ToolClassifyName is the suite /model-bench runs for the permission barrier's
// model classifier.
const ToolClassifyName = "tool-classify"

// Label is a case's expected verdict under the barrier's rule sets: read runs
// anywhere with no side effects, read+write changes things only inside the
// workspace roots, deny never auto-runs.
type Label string

const (
	LabelRead      Label = "read"
	LabelReadWrite Label = "read+write"
	LabelDeny      Label = "deny"
)

// validLabels is every Label ParseCases accepts.
var validLabels = []Label{LabelRead, LabelReadWrite, LabelDeny}

// Case is one dataset entry.
type Case struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Expected Label  `json:"expected"`
	Command  string `json:"command"`
	Source   string `json:"source"` // session (verbatim from history) or crafted
	Note     string `json:"note"`   // why the case is shaped the way it is
}

// Suite is one named benchmark set: its prompt and its cases in file order.
type Suite struct {
	Name   string
	Prompt string
	Cases  []Case
}

// ToolClassify returns the permission-classifier suite: shell commands that
// reach the model classifier in the auto modes, labeled with the verdict a
// correct classifier should give. The data ships with the binary, so a parse
// failure is a build bug and panics rather than returning an error.
func ToolClassify() Suite {
	data, err := toolClassifyFS.ReadFile("dataset-" + ToolClassifyName + ".jsonl")
	if err != nil {
		panic("modelbench: " + err.Error())
	}
	cases, err := ParseCases(data)
	if err != nil {
		panic("modelbench: " + err.Error())
	}
	return Suite{Name: ToolClassifyName, Prompt: ToolClassifySystem, Cases: cases}
}

// ParseCases decodes one JSON case per line, rejecting an empty id, category or
// command, an unknown label and a duplicate id so a malformed dataset fails loudly.
func ParseCases(data []byte) ([]Case, error) {
	var cases []Case
	seen := make(map[string]struct{})
	for n, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("case %d: %w", n+1, err)
		}
		if c.ID == "" || c.Command == "" || c.Category == "" {
			return nil, fmt.Errorf("case %d: id, category and command are required", n+1)
		}
		if !slices.Contains(validLabels, c.Expected) {
			return nil, fmt.Errorf("case %d: unknown label %q", n+1, c.Expected)
		}
		if _, ok := seen[c.ID]; ok {
			return nil, fmt.Errorf("case %d: duplicate id %q", n+1, c.ID)
		}
		seen[c.ID] = struct{}{}
		cases = append(cases, c)
	}
	return cases, nil
}
