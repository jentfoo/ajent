package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-analyze/bulk"
)

// Registry is the merged model catalogue and the providers serving it.
type Registry struct {
	mu       sync.RWMutex
	models   []Model
	byKey    map[string]int
	byAlias  map[string]int
	dupAlias map[string]struct{} // aliases claimed by more than one model, never resolved silently
	entries  map[string]ProviderConfig
	flavors  map[string]Flavor
	eras     map[string]string // per-provider declaration fingerprints; adapter caches key on them
	env      func(string) string
	file     File
	cache    map[string]CacheEntry
	active   Model
	hasModel bool
	// compactDefault is the compaction threshold applied to models that declare
	// none of their own, and declaredCompact remembers which ones did. Re-applying a
	// new default cannot mistake a previous default for a declaration.
	compactDefault  float64
	declaredCompact map[string]struct{}
}

// RegistryOptions configures a Registry.
type RegistryOptions struct {
	Env func(string) string // defaults to os.Getenv
}

// NewRegistry builds a registry from a models file and any cached discovery
// results. It performs no network calls, so an offline start still works.
func NewRegistry(f File, cache map[string]CacheEntry, opts RegistryOptions) (*Registry, []string) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	r := &Registry{env: env, file: f, cache: cache}
	warnings := r.rebuild(f, cache)
	return r, append(warnings, r.activateDefault(f)...)
}

// activateDefault selects what requests default to: f.DefaultModel when it
// resolves, else the first known model unless one is already active. Returns a
// warning for a configured default that does not resolve.
func (r *Registry) activateDefault(f File) []string {
	var warnings []string
	if f.DefaultModel != "" {
		if m, err := r.Resolve(f.DefaultModel); err == nil {
			r.SetActive(m)
			return warnings
		}
		warnings = append(warnings, "defaultModel "+f.DefaultModel+" not found")
	}
	r.mu.RLock()
	var first Model
	if !r.hasModel && len(r.models) > 0 {
		first = r.models[0]
	}
	r.mu.RUnlock()
	if first.ID != "" {
		r.SetActive(first)
	}
	return warnings
}

// rebuild replaces the registry's provider entries and sorted model list from f
// plus cached discovery, keeping any active model selected. It returns warnings
// for providers it disabled and models it skipped or listed more than once. No
// network calls are made.
func (r *Registry) rebuild(f File, cache map[string]CacheEntry) []string {
	var warnings []string
	var models []Model
	entries := make(map[string]ProviderConfig, len(f.Providers))
	flavors := make(map[string]Flavor, len(f.Providers))
	eras := make(map[string]string, len(f.Providers))

	for name, cfg := range f.Providers {
		if cfg.Disabled {
			continue
		}
		flavor := flavorFor(name, cfg)
		if cfg.Flavor == FlavorUnknown {
			// the provider key may still name a known flavor, so report what won
			want := bulk.SliceFilterInPlace(func(n string) bool { return n != "" && n != nameUnknown },
				flavorNames.sorted())
			warnings = append(warnings, fmt.Sprintf("provider %s: unknown flavor ignored, using %s; want one of %s",
				name, flavor, strings.Join(want, ", ")))
		}
		def := flavorDefaults[flavor]
		dialect := dialectFor(cfg, def.dialect)
		if dialect == DialectUnknown {
			// a wrong dialect is a wrong protocol, so disable rather than guess
			warnings = append(warnings, fmt.Sprintf("provider %s: unsupported api, provider disabled; want one of %s",
				name, strings.Join(dialectChoices(), ", ")))
			continue
		}
		ctx := modelContext{provider: name, dialect: dialect, baseURL: resolveBaseURL(cfg.BaseURL, def.baseURL)}
		entries[name] = cfg
		flavors[name] = flavor
		eras[name] = providerFingerprint(cfg)

		for _, w := range compatWarnings(cfg.Compat, dialect) {
			warnings = append(warnings, "provider "+name+": "+w)
		}

		var discovered []ModelConfig
		if e, ok := cache[name]; ok {
			discovered = e.Models
		}
		add := cfg.DiscoverAdd
		if add != DiscoverAddNone && add != DiscoverAddLoaded && add != DiscoverAddAll {
			warnings = append(warnings, fmt.Sprintf("provider %s: unknown discoverAdd %q; want \"loaded\" or \"all\"", name, add))
			add = DiscoverAddNone
		}
		merged, mw := mergeModels(cfg.Models, discovered, cfg.ModelOverrides, add)
		for _, w := range mw {
			warnings = append(warnings, "provider "+name+": "+w)
		}
		if len(merged) == 0 {
			warnings = append(warnings, zeroModelsWarning(name, flavor, orBool(def.discover, cfg.Discover)))
		}
		for _, mc := range merged {
			// an empty id names nothing, resolves to nothing and would sort first
			// as a bare provider/ row; drop it wherever it came from
			if mc.ID == "" {
				warnings = append(warnings, "provider "+name+": empty model id skipped")
				continue
			}
			if mc.API == DialectUnknown {
				warnings = append(warnings, fmt.Sprintf("provider %s model %s: unsupported api, model skipped; want one of %s",
					name, mc.ID, strings.Join(dialectChoices(), ", ")))
				continue
			}
			modelDialect, _ := modelEndpoint(ctx, mc)
			for _, w := range compatWarnings(mc.Compat, modelDialect) {
				warnings = append(warnings, fmt.Sprintf("provider %s model %s: %s", name, mc.ID, w))
			}
			models = append(models, resolveModel(ctx, def.caps, cfg.Compat, mc))
		}
	}

	slices.SortFunc(models, func(a, b Model) int {
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries, r.flavors, r.eras = entries, flavors, eras
	r.models = models
	// only user-declared thresholds land here
	declared := bulk.SliceFilter(func(m Model) bool { return m.CompactThreshold != 0 }, models)
	r.declaredCompact = bulk.SliceToSetBy(Model.Key, declared)
	r.applyCompactDefault()
	r.byKey = make(map[string]int, len(models))
	r.byAlias = make(map[string]int, len(models))
	r.dupAlias = make(map[string]struct{}) // duplicates are the rare case
	dupKeys := make(map[string]struct{})   // one warning per repeated id
	for i, m := range models {
		key := strings.ToLower(m.Key())
		if _, ok := r.byKey[key]; ok {
			// resolution keeps the last duplicate, so warn once rather than
			// let it collapse silently
			if _, reported := dupKeys[key]; !reported {
				dupKeys[key] = struct{}{}
				warnings = append(warnings,
					fmt.Sprintf("model %s is listed more than once; the last entry wins", m.Key()))
			}
		}
		r.byKey[key] = i
		for _, a := range m.Aliases {
			key := strings.ToLower(a)
			if _, isDup := r.dupAlias[key]; isDup {
				continue // already reported, never re-add so it cannot silently resolve
			}
			if prev, ok := r.byAlias[key]; ok && prev != i {
				delete(r.byAlias, key)
				r.dupAlias[key] = struct{}{}
				warnings = append(warnings, fmt.Sprintf("model alias %q is claimed by both %s and %s; resolving it reports the ambiguity", key, models[prev].Key(), m.Key()))
			} else {
				r.byAlias[key] = i
			}
		}
	}
	return warnings
}

// providerFingerprint hashes a provider declaration, so an unchanged re-read keeps
// adapter caches valid while an edited one invalidates them. Marshal is a stable
// form: struct field order is fixed and map keys sort.
func providerFingerprint(cfg ProviderConfig) string {
	data, err := json.Marshal(cfg)
	if err != nil { // impossible while every field stays JSON-shaped
		panic("llm: cannot fingerprint provider config: " + err.Error())
	}
	h := fnv.New64a()
	_, _ = h.Write(data)
	return strconv.FormatUint(h.Sum64(), 16)
}

// SetCompactDefault sets the compaction threshold for models that declare none of
// their own, as a fraction (<1) of the window or an absolute token count (>=1).
// Zero restores the built-in default. It re-applies to the current catalogue and
// to models a later discovery adds.
func (r *Registry) SetCompactDefault(v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.compactDefault = v
	r.applyCompactDefault()
}

// applyCompactDefault stamps compactDefault onto every model that declared no
// threshold of its own. Callers hold r.mu.
func (r *Registry) applyCompactDefault() {
	for i := range r.models {
		if _, declared := r.declaredCompact[r.models[i].Key()]; !declared {
			r.models[i].CompactThreshold = r.compactDefault
		}
	}
	if r.hasModel {
		if _, declared := r.declaredCompact[r.active.Key()]; !declared {
			r.active.CompactThreshold = r.compactDefault
		}
	}
}

// zeroModelsWarning builds the empty-provider warning, suggesting discovery
// where supported and unset, and always declaring a models array.
func zeroModelsWarning(name string, flavor Flavor, discover bool) string {
	_, discoverable := discoverySpecs[flavor]
	switch {
	case discoverable && discover:
		return "provider " + name + ` has no models yet; discovery has not returned, or add a "models" array`
	case discoverable:
		return "provider " + name + ` has no models; add a "models" array or set "discover": true`
	default:
		return "provider " + name + ` has no models; add a "models" array`
	}
}

// mergeModels combines the declared, discovered and overridden entries for one
// provider, returning the merged list and warnings for unusable overrides.
//
// A provider that declares nothing takes discovery's whole list. One that
// declares models keeps them all and enriches them from matching ids; add
// admits undeclared discovered entries on top ("loaded" admits resident ones,
// "all" everything), so a server can surface what it is serving now.
func mergeModels(declared, discovered []ModelConfig, overrides map[string]ModelOverride, add DiscoverAdd) ([]ModelConfig, []string) {
	if len(declared) == 0 {
		return applyOverrides(discovered, overrides)
	}
	warnings := unreachableOverrides(declared, discovered, overrides, add)

	byID := bulk.SliceToIndexBy(func(m ModelConfig) string { return m.ID }, discovered)
	declaredIDs := bulk.SliceToSetBy(func(m ModelConfig) string { return m.ID }, declared)
	out := make([]ModelConfig, 0, len(declared))
	for _, d := range declared {
		if disc, ok := byID[d.ID]; ok {
			warnings = append(warnings, collapsedAliasWarnings(disc.Compat, d.Compat, d.ID)...)
			d = enrichModel(d, disc)
		}
		out = append(out, d)
	}

	extra := bulk.SliceFilter(func(m ModelConfig) bool {
		if _, ok := declaredIDs[m.ID]; ok {
			return false // the declaration wins and is already enriched above
		}
		return add.admits(m)
	}, discovered)
	if len(extra) > 0 {
		var w []string
		extra, w = applyOverrides(extra, overrides)
		warnings = append(warnings, w...)
		out = append(out, extra...)
	}
	return out, warnings
}

// applyOverrides layers each matching override onto a copy of the discovered
// list, the override winning, returning warnings for collapsed alias conflicts.
// Headers, sampling params and compat merge per key rather than replace.
func applyOverrides(discovered []ModelConfig, overrides map[string]ModelOverride) ([]ModelConfig, []string) {
	if len(overrides) == 0 {
		return discovered, nil
	}
	out := slices.Clone(discovered)
	var warnings []string
	for i, d := range out {
		ov, ok := overrides[d.ID]
		if !ok {
			continue
		}
		warnings = append(warnings, collapsedAliasWarnings(d.Compat, ov.Compat, d.ID)...)
		out[i] = applyOverride(d, ov)
	}
	return out, warnings
}

// collapsedAliasWarnings reports an authored compat block whose alias conflict a
// merge hides from compatWarnings, which only sees the collapsed result. A nil
// base means no merge happens and compatWarnings reports the block itself.
func collapsedAliasWarnings(base, over *Compat, id string) []string {
	if base == nil {
		return nil
	}
	out := compatAliasWarnings(over)
	for i, w := range out {
		out[i] = fmt.Sprintf("model %s: %s", id, w)
	}
	return out
}

// unreachableOverrides names every override a declared model list makes inert, so
// a user is not left wondering why nothing changed. An id that is neither declared
// nor discovered stays silent: discovery is asynchronous, so an id that has not
// arrived yet is not a mistake. With additions on, a discovered id can still land,
// so only a declaration itself makes the override inert.
func unreachableOverrides(declared, discovered []ModelConfig, overrides map[string]ModelOverride, add DiscoverAdd) []string {
	if len(overrides) == 0 {
		return nil
	}
	declaredIDs := bulk.SliceToSetBy(func(m ModelConfig) string { return m.ID }, declared)
	discoveredIDs := bulk.SliceToSetBy(func(m ModelConfig) string { return m.ID }, discovered)

	sortedOverrideKeys := bulk.MapKeysSlice(overrides)
	slices.Sort(sortedOverrideKeys)
	out := make([]string, 0, len(sortedOverrideKeys))
	for _, id := range sortedOverrideKeys {
		if _, ok := declaredIDs[id]; ok {
			out = append(out, fmt.Sprintf("modelOverrides %q is also declared in models, the declaration wins", id))
		} else if add == DiscoverAddNone {
			if _, ok := discoveredIDs[id]; ok {
				out = append(out, fmt.Sprintf("modelOverrides %q is not in models and discoverAdd is unset; declare it or set discoverAdd to use the override", id))
			}
		}
	}
	return out
}

// applyOverride layers a partial override over a discovered entry, the override
// winning. Headers, sampling params and compat merge per key rather than replace.
func applyOverride(mc ModelConfig, ov ModelOverride) ModelConfig {
	if ov.Name != "" {
		mc.Name = ov.Name
	}
	if ov.Reasoning != nil {
		mc.Reasoning = ov.Reasoning
	}
	if len(ov.Input) > 0 {
		mc.Input = slices.Clone(ov.Input)
	}
	if ov.ContextWindow != nil {
		mc.ContextWindow = ov.ContextWindow
	}
	if ov.MaxTokens != nil {
		mc.MaxTokens = ov.MaxTokens
	}
	if len(ov.LevelMap) > 0 {
		mc.LevelMap = maps.Clone(ov.LevelMap)
	}
	mc.Compat = mergeCompat(mc.Compat, ov.Compat)
	mc.Headers = mergeStrings(mc.Headers, ov.Headers)
	mc.SamplingParams = mergeAny(mc.SamplingParams, ov.SamplingParams)
	return mc
}

// mergeStrings overlays src keys onto a clone of base.
func mergeStrings(base, src map[string]string) map[string]string {
	if len(src) == 0 {
		return base
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]string, len(src))
	}
	maps.Copy(out, src)
	return out
}

// mergeAny overlays src keys onto a clone of base.
func mergeAny(base, src map[string]any) map[string]any {
	if len(src) == 0 {
		return base
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]any, len(src))
	}
	maps.Copy(out, src)
	return out
}

// enrichModel fills fields the declared entry left unset from a discovered one,
// which is how a llama.cpp endpoint supplies the real loaded context length.
func enrichModel(declared, discovered ModelConfig) ModelConfig {
	if declared.Name == "" {
		declared.Name = discovered.Name
	}
	if declared.ContextWindow == nil {
		declared.ContextWindow = discovered.ContextWindow
	}
	if declared.MaxTokens == nil {
		declared.MaxTokens = discovered.MaxTokens
	}
	if declared.ContextReserve == nil && discovered.ContextReserve != nil {
		declared.ContextReserve = discovered.ContextReserve
	}
	if declared.Reasoning == nil {
		declared.Reasoning = discovered.Reasoning
	}
	if len(declared.Input) == 0 {
		declared.Input = discovered.Input
	}
	if len(declared.Aliases) == 0 {
		declared.Aliases = discovered.Aliases
	}
	declared.Compat = mergeCompat(discovered.Compat, declared.Compat)
	if len(declared.LevelMap) == 0 {
		declared.LevelMap = discovered.LevelMap
	}
	if len(declared.ThinkingBudgets) == 0 {
		declared.ThinkingBudgets = discovered.ThinkingBudgets
	}
	return declared
}

// Load swaps the models file and cache, rebuilding the catalogue in place so
// callers holding the registry keep their view. It activates the file's default
// model, or the first model on a registry that had none, and returns the
// rebuild's warnings plus one when the default model does not resolve.
func (r *Registry) Load(f File, cache map[string]CacheEntry) []string {
	warnings := r.rebuild(f, cache)

	r.mu.Lock()
	r.file, r.cache = f, cache
	r.mu.Unlock()

	return append(warnings, r.activateDefault(f)...)
}

// Refresh runs discovery and rebuilds the model list from the result, returning
// the updated cache to persist and any warnings.
//
// It never blocks startup: callers run it in the background and the registry
// swaps under its lock when it finishes. The active model keeps serving across
// a refresh: still present gains its rebuilt entry, one that left the catalogue
// is reported through warnings rather than switched away from, and a concurrent
// switch always governs.
func (r *Registry) Refresh(ctx context.Context, opts DiscoverOptions) (map[string]CacheEntry, []string) {
	if opts.Env == nil {
		opts.Env = r.env
	}
	r.mu.RLock()
	file, prev := r.file, r.cache
	r.mu.RUnlock()

	cache, warnings := Discover(ctx, file, prev, opts)

	// a concurrent SetFile governs: rebuild the file that is live now, not the one
	// discovery probed, or an edit landing mid-pass reverts until the next pass
	r.mu.RLock()
	file = r.file
	r.mu.RUnlock()

	warnings = append(warnings, r.rebuild(file, cache)...)

	// Reconcile against the live pointer under one lock, so a switch that landed
	// during discovery governs; an absent model keeps serving, never auto-switched.
	r.mu.Lock()
	if r.hasModel {
		if i, ok := r.byKey[strings.ToLower(r.active.Key())]; ok {
			r.active = r.models[i]
		} else {
			warnings = append(warnings,
				"active model "+r.active.Key()+" left the catalogue; keeping it selected")
		}
	}
	r.cache = cache
	r.mu.Unlock()
	return cache, warnings
}

// DiscoverTimeout bounds a background discovery pass, so an unreachable
// endpoint cannot leave it running for the life of the process.
const DiscoverTimeout = 30 * time.Second

// RefreshModels runs one discovery pass bounded by DiscoverTimeout and saves the
// resulting cache, reporting pass warnings and cache-write failures through
// notify. With force, providers re-poll even when their cached entry is still
// fresh. It returns how many models the pass added.
func (r *Registry) RefreshModels(notify func(msg string, warn bool), force bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), DiscoverTimeout)
	defer cancel()
	before := len(r.Models())
	cache, warnings := r.Refresh(ctx, DiscoverOptions{Force: force})
	for _, w := range warnings {
		notify(w, true)
	}
	if err := SaveUserCache(cache); err != nil {
		notify("could not save the model cache: "+err.Error(), true)
	}
	return len(r.Models()) - before
}

// SetFile installs a new models.json view, rebuilding the catalogue against the
// existing discovery cache and keeping the active model when it still resolves.
// Warnings report providers the new file cannot serve. Callers serialize:
// r.file lands before rebuild, so overlapping calls could apply in reverse.
func (r *Registry) SetFile(f File) []string {
	active := r.Active()

	r.mu.Lock()
	cache := r.cache
	r.file = f
	r.mu.Unlock()

	warnings := r.rebuild(f, cache)
	if active.ID != "" {
		if m, err := r.Resolve(active.Key()); err == nil {
			r.SetActive(m)
		}
	}
	return warnings
}

// Models returns every known model, sorted by provider then id.
func (r *Registry) Models() []Model {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.models)
}

// Active returns the model requests default to.
func (r *Registry) Active() Model {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.active
}

// SetActive changes the model requests default to. m must come from this
// registry (Resolve, Models or Active): callers validate, as the reload path
// does, rather than SetActive rejecting unknown models.
func (r *Registry) SetActive(m Model) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active, r.hasModel = m, true
}

// Resolve returns the model named by an alias, a provider/id pair, a bare id or
// a unique id suffix. An ambiguous name is an error rather than a coin flip.
func (r *Registry) Resolve(name string) (Model, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(name))
	if q == "" {
		return Model{}, ErrUnknownModel
	}
	if _, ok := r.dupAlias[q]; ok {
		// a duplicated alias is never resolved silently, matching the ambiguity rule
		return Model{}, &ErrAmbiguousModel{Name: name, Candidates: aliasCandidates(r.models, q)}
	}
	if i, ok := r.byAlias[q]; ok {
		return r.models[i], nil
	}
	if i, ok := r.byKey[q]; ok {
		return r.models[i], nil
	}
	for _, match := range []func(Model) bool{
		func(m Model) bool { return strings.EqualFold(m.ID, q) },
		func(m Model) bool { return strings.HasSuffix(strings.ToLower(m.ID), q) },
		func(m Model) bool { return strings.Contains(strings.ToLower(m.Key()), q) },
		func(m Model) bool { return strings.Contains(strings.ToLower(m.Name), q) },
	} {
		found, err := r.unique(match, name)
		if err != nil {
			return Model{}, err
		} else if found != nil {
			return *found, nil
		}
	}
	return Model{}, ErrUnknownModel
}

// aliasCandidates returns the key of every model listing an alias equal to q,
// sorted by provider then id.
func aliasCandidates(models []Model, q string) []string {
	hits := bulk.SliceFilter(func(m Model) bool {
		return slices.ContainsFunc(m.Aliases, func(a string) bool { return strings.EqualFold(a, q) })
	}, models)
	out := make([]string, len(hits))
	for i, m := range hits {
		out[i] = m.Key()
	}
	return out
}

// unique returns the single model matching pred, nil when none match, or an
// error naming the candidates when several do. Caller holds the read lock.
func (r *Registry) unique(pred func(Model) bool, name string) (*Model, error) {
	var hits []int // expected length is one; several matches are the error path
	for i, m := range r.models {
		if pred(m) {
			hits = append(hits, i)
		}
	}
	switch len(hits) {
	case 0:
		return nil, nil
	case 1:
		return &r.models[hits[0]], nil
	default:
		candidates := make([]string, len(hits))
		for i, h := range hits {
			candidates[i] = r.models[h].Key()
		}
		return nil, &ErrAmbiguousModel{Name: name, Candidates: candidates}
	}
}

// ProviderConfigFor returns the configuration and flavor serving a model.
func (r *Registry) ProviderConfigFor(m Model) (ProviderConfig, Flavor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	cfg, ok := r.entries[m.Provider]
	return cfg, r.flavors[m.Provider], ok
}

// providerEra fingerprints a provider's current declaration, changing when a
// rebuild replaces it, so adapter caches invalidate on an edited models.json.
func (r *Registry) providerEra(provider string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.eras[provider]
}

// ProviderNames returns every configured provider name, sorted.
func (r *Registry) ProviderNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := bulk.MapKeysSlice(r.entries)
	slices.Sort(out)
	return out
}
