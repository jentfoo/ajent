package session

import (
	"encoding/json"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
)

// Type discriminates an entry so its opaque payload decodes correctly and an
// unknown type survives a round trip.
type Type string

const (
	TypeSession       Type = "session"
	TypeSessionName   Type = "session_name"
	TypeMessage       Type = "message"
	TypeCompaction    Type = "compaction"
	TypeModelChange   Type = "model_change"
	TypeSettingChange Type = "setting_change"
	TypeNotice        Type = "notice"
	TypeCustom        Type = "custom"
	// TypeHead is a branch cursor: no payload, the parent id names the entry a
	// rewind or fork moved the head to and an empty parent a new root. A cursor
	// is an ordinary tree node later entries chain through, replay ignores it,
	// and only SetHead writes one.
	TypeHead Type = "head"
)

// sessionVersion is the transcript format. A reader refuses a larger major.
const sessionVersion = 1

// Version returns the current transcript format, for stamping a fresh SessionData.
func Version() int { return sessionVersion }

// Entry is one line of the transcript, linked to its parent for branching.
type Entry struct {
	ID       string          `json:"id"`
	ParentID string          `json:"parentId,omitempty"` // previous head this entry branches from, empty = root
	Type     Type            `json:"type"`
	TS       int64           `json:"ts"`             // unix milliseconds
	Data     json.RawMessage `json:"data,omitempty"` // opaque payload whose shape follows Type
}

// Decode unmarshals the entry payload into v. An entry without a payload leaves
// v untouched and reports success.
func (e Entry) Decode(v any) error {
	if len(e.Data) == 0 {
		return nil
	}
	return json.Unmarshal(e.Data, v)
}

// SessionData is the first entry of every session file.
type SessionData struct {
	Version   int    `json:"version"`
	Cwd       string `json:"cwd,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Model     string `json:"model,omitempty"` // llm.Model.Key()
	Branch    string `json:"branch,omitempty"`
	Commit    string `json:"commit,omitempty"`
	Name      string `json:"name,omitempty"` // optional human-readable id, workspace scoped
}

// MessageData is one appended message and what the stream reported with it.
type MessageData struct {
	Message  llm.Message    `json:"message"`
	Stop     llm.StopReason `json:"stop,omitempty"` // assistant messages only
	Usage    llm.Usage      `json:"usage,omitzero"`
	Injected bool           `json:"injected,omitempty"` // system context excluded from prompt recall
	Replayed bool           `json:"replayed,omitempty"` // injected context that still belongs in restored scrollback
	Origin   string         `json:"origin,omitempty"`   // submitter of a non-typed prompt, "controller" today
	// QueueIDs names the queue rows this message landed for; attached surfaces
	// resolve their pending rows by it. Render ignores it.
	QueueIDs []string `json:"queueIds,omitempty"`
}

// CompactionData records a context reduction without deleting anything.
type CompactionData struct {
	Summary          string          `json:"summary,omitempty"`
	FirstKeptEntryID string          `json:"firstKeptEntryId,omitempty"`
	Before           int             `json:"before,omitzero"`
	After            int             `json:"after,omitzero"`
	Reduce           *Reduce         `json:"reduce,omitempty"` // structural plan replayed on every rebuild
	Details          json.RawMessage `json:"details,omitempty"`
	// Head is the checkpoint head the model saw, built by loop.SummaryHead. Zero
	// on transcripts recorded before the field, which fall back to the inline
	// header-plus-summary build at replay.
	Head llm.Message `json:"head,omitempty"`
}

// rewritesHistory reports whether this compaction changes what the branch sends,
// through a cut, a drop, a stub or a thinking strip. When it does, the prompt
// sizes recorded against the surviving messages describe a request that no longer
// exists, so a rebuild must re-measure rather than replay them. A plan that only
// carries Stats changed nothing and stays replayable.
func (c CompactionData) rewritesHistory() bool {
	if c.FirstKeptEntryID != "" || c.Summary != "" {
		return true
	}
	r := c.Reduce
	return r != nil && (len(r.Stubs) > 0 || len(r.Drop) > 0 || r.StripThinking)
}

// NameData records a session name set or changed after creation.
type NameData struct {
	Name string `json:"name"`
}

// ModelData records a model switch.
type ModelData struct {
	Model  string `json:"model"` // llm.Model.Key()
	Reason string `json:"reason,omitempty"`
}

// SettingData records one setting change (reasoning level, tool set, ...).
type SettingData struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// NoticeData is a user-visible notice worth replaying.
type NoticeData struct {
	Message string      `json:"message"`
	Level   agent.Level `json:"level,omitempty"`
}

// CustomData is opaque extension state that survives a resume.
type CustomData struct {
	CustomType string          `json:"customType"`
	Data       json.RawMessage `json:"data,omitempty"`
}
