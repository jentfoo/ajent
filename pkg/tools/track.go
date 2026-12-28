package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Record is what a tool observed about a file when it last read it.
type Record struct {
	ModTime  time.Time
	Size     int64
	Hash     string      // sha256 of the content
	edited   []lineRange // lines this session's edits wrote, measured against Hash
	complete bool        // every line was displayed; a partial observation never dedupes an @ref
	noteOnly bool        // image read that landed the gate's disabled note, not the picture
}

// Tracker records what the session has observed so @ref expansion can dedupe
// against an unchanged in-context read or listing, and which lines this
// session's edits have written. Safe for concurrent use.
type Tracker struct {
	mu   sync.Mutex
	m    map[string]Record // files, keyed by resolved path
	dirs map[string]string // directory fingerprint, keyed by resolved path
}

// NewTracker returns an empty tracker.
func NewTracker() *Tracker {
	return &Tracker{m: make(map[string]Record), dirs: make(map[string]string)}
}

// markEdited adds rs to the lines edits have written in path. The ranges hang off
// the current observation, so the next Observe of new content drops them.
func (t *Tracker) markEdited(path string, rs []lineRange) {
	if len(rs) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	rec, ok := t.m[path]
	if !ok {
		return // no observation to measure the lines against
	}
	rec.edited = append(rec.edited, rs...)
	t.m[path] = rec
}

// editedFor returns the lines edits have written in path, empty unless data is
// still the content those line numbers were measured against.
func (t *Tracker) editedFor(path string, data []byte) []lineRange {
	t.mu.Lock()
	defer t.mu.Unlock()

	rec, ok := t.m[path]
	if !ok || rec.Hash != hashBytes(data) {
		return nil
	}
	return slices.Clone(rec.edited)
}

// hashBytes returns the hex sha256 of data.
func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Observe records the state of data read from path, along with its file info.
// complete reports whether everything a re-read would show was displayed; only
// a complete observation dedupes a later @ref. Content identical to the prior
// observation keeps its recorded edit lines and completeness, since those still
// name the same text.
func (t *Tracker) Observe(path string, data []byte, info os.FileInfo, complete bool) {
	t.observe(path, hashBytes(data), info, complete, false)
}

// ObserveImage records an unpaged image read. A gate-blocked read, reduced to
// the disabled note, vouches only while images stay disabled (see Unchanged).
func (t *Tracker) ObserveImage(path string, data []byte, info os.FileInfo) {
	t.observe(path, hashBytes(data), info, true, !ImagesEnabled())
}

// observe records one observation by content hash, noteOnly marking a
// gate-blocked image read.
func (t *Tracker) observe(path, hash string, info os.FileInfo, complete, noteOnly bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.m == nil {
		t.m = make(map[string]Record)
	}
	var mod time.Time
	var size int64
	if info != nil {
		mod = info.ModTime()
		size = info.Size()
	}
	rec := Record{ModTime: mod, Size: size, Hash: hash, complete: complete, noteOnly: noteOnly}
	if prev, ok := t.m[path]; ok && prev.Hash == rec.Hash {
		rec.edited = prev.edited
		rec.complete = rec.complete || prev.complete
	}
	t.m[path] = rec
}

// ObserveDir records the current entry list of dir so @ expansion can skip a
// repeat listing whose output would be identical.
func (t *Tracker) ObserveDir(dir string, entries []os.DirEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.dirs == nil {
		t.dirs = make(map[string]string)
	}
	t.dirs[dir] = dirFingerprint(entries)
}

// UnchangedDir reports whether dir's current entry list matches the last one
// observed, so an @ listing would repeat identical text.
func (t *Tracker) UnchangedDir(dir string) bool {
	t.mu.Lock()
	fp, ok := t.dirs[dir]
	t.mu.Unlock()
	if !ok {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return dirFingerprint(entries) == fp
}

// dirFingerprint hashes a listing the way ls renders it: names sorted with a '/'
// suffix on directories. ReadDir returns entries sorted by name.
func dirFingerprint(entries []os.DirEntry) string {
	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		b.WriteString(name)
		b.WriteByte('\n')
	}
	return hashBytes([]byte(b.String()))
}

// Unchanged reports whether path was observed earlier in the session with all
// of its content displayed and still matches what was recorded. It is false for
// a file never observed, or last seen only through a window.
func (t *Tracker) Unchanged(path string) bool {
	t.mu.Lock()
	rec, ok := t.m[path]
	t.mu.Unlock()
	if !ok || !rec.complete {
		return false
	}
	if rec.noteOnly && ImagesEnabled() { // the gate turned on: the note no longer vouches
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if specialFile(fi.Mode()) { // never open a pipe or device just to dedupe
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return hashBytes(data) == rec.Hash && fi.ModTime().Equal(rec.ModTime) && fi.Size() == rec.Size
}

// Reset drops every observation. Call it when the context no longer reflects
// what was read, so an @ reference re-injects instead of deduping against it.
func (t *Tracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()

	clear(t.m)
	clear(t.dirs)
}

// Records returns a snapshot of the observed paths and their records.
func (t *Tracker) Records() map[string]Record {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.m == nil {
		return map[string]Record{}
	}
	return maps.Clone(t.m)
}
