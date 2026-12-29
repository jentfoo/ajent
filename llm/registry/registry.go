package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/internal/wire"
)

// Registry is the merged model catalogue plus each provider's configuration.
// Every mutating entry point computes one whole snapshot outside the lock and
// swaps it in under one write lock, so a reader never sees a new catalogue
// beside an old file.
type Registry struct {
	mu   sync.RWMutex
	snap *snapshot
	// env, transport, log and userAgent are what every adapter and discovery
	// client built from this registry carries. See RegistryOptions.
	env       func(string) string
	transport http.RoundTripper
	log       func(llm.HTTPLogEvent)
	userAgent string
	onWarning func(Warning)
}

// snapshot is one consistent view of the registry's mutable state, immutable
// once installed: a change swaps a new one in rather than editing a field.
type snapshot struct {
	file     config.File
	cache    map[string]config.CacheEntry
	models   []llm.Model
	byKey    map[string]int
	byAlias  map[string]int
	dupAlias map[string]struct{} // aliases claimed by more than one model, never resolved silently
	entries  map[string]config.ProviderConfig
	flavors  map[string]llm.Flavor
	eras     map[string]string // per-provider declaration fingerprints; adapter caches key on them
	active   llm.Model
	hasModel bool
}

// live returns the installed snapshot. Snapshots never change once installed,
// so the pointer is safe to read past the lock.
func (r *Registry) live() *snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.snap
}

// apply installs snap under the write lock, so every field flips together.
func (r *Registry) apply(snap *snapshot) {
	r.mu.Lock()
	r.snap = snap
	r.mu.Unlock()
}

// applyFrom installs snap only while expected is still live, so a change that
// landed while the caller computed outside the lock is never reverted. False
// leaves the live snapshot untouched for the caller to recompute against.
func (r *Registry) applyFrom(expected, snap *snapshot) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.snap != expected {
		return false
	}
	r.snap = snap
	return true
}

// RegistryOptions configures a Registry.
type RegistryOptions struct {
	Env       func(string) string // defaults to os.Getenv
	UserAgent string              // empty uses the package default
	Transport http.RoundTripper   // tests inject, also used by discovery
	// Log sees one call per request attempt, with its outcome (status, transport
	// error or request construction error) and credentials already redacted. It
	// runs synchronously on the request goroutine, so keep it cheap or hand off.
	Log func(llm.HTTPLogEvent)
	// OnWarning receives every Warning the registry produces, in addition to the
	// slice each constructor returns. It runs synchronously and may be called
	// concurrently, so keep it cheap and safe.
	OnWarning func(Warning)
}

// NewRegistry builds a registry from a models file and any cached discovery
// results. It performs no I/O: the caller decoded both. It also makes no
// network calls, so an offline start still works.
//
// Warnings are never fatal, but some mean a provider or model was skipped:
// surface them even for an in-memory config, where a swallowed warning turns
// into a later resolve error with the cause gone.
func NewRegistry(f config.File, cache map[string]config.CacheEntry, opts RegistryOptions) (*Registry, []Warning) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	r := &Registry{env: env, transport: opts.Transport, log: opts.Log,
		userAgent: opts.UserAgent, onWarning: opts.OnWarning}

	f, fw := canonicalFile(f)
	cache, cw := canonicalCache(cache)
	snap, warnings := r.rebuild(f, cache, nil)
	r.apply(snap)
	warnings = append(append(fw, cw...), warnings...)
	warnings = append(warnings, r.activateDefault(f)...)
	r.emitWarnings(warnings)
	return r, warnings
}

// emitWarnings delivers each warning to OnWarning when set, in the order of
// the slice the constructor returns.
func (r *Registry) emitWarnings(warnings []Warning) {
	if r.onWarning == nil {
		return
	}
	for _, w := range warnings {
		r.onWarning(w)
	}
}

// activateDefault selects what requests default to: f.DefaultModel when it
// resolves, else the first known model unless one is already active. Returns a
// warning for a configured default that does not resolve.
func (r *Registry) activateDefault(f config.File) []Warning {
	var warnings []Warning
	if f.DefaultModel != "" {
		if m, err := r.Resolve(f.DefaultModel); err == nil {
			r.SetActive(m)
			return warnings
		}
		warnings = append(warnings, Warning{
			Kind: WarningDefaultModelUnknown, Model: f.DefaultModel,
			Message: "defaultModel " + f.DefaultModel + " not found",
		})
	}
	s := r.live()
	var first llm.Model
	if !s.hasModel && len(s.models) > 0 {
		first = s.models[0]
	}
	if first.ID != "" {
		r.SetActive(first)
	}
	return warnings
}

// rebuild computes the catalogue from f plus cached discovery without touching
// the live registry, returning the next snapshot and warnings for providers it
// disabled and models it skipped or listed more than once. prev carries the
// active model to keep serving, nil for a registry that has none. No network
// calls are made.
func (r *Registry) rebuild(f config.File, cache map[string]config.CacheEntry, prev *snapshot) (*snapshot, []Warning) {
	var warnings []Warning
	var models []llm.Model
	entries := make(map[string]config.ProviderConfig, len(f.Providers))
	flavors := make(map[string]llm.Flavor, len(f.Providers))
	eras := make(map[string]string, len(f.Providers))

	names := bulk.MapKeysSlice(f.Providers)
	slices.Sort(names) // deterministic warning order regardless of map iteration
	for _, name := range names {
		cfg := f.Providers[name]
		if cfg.Disabled {
			continue
		}
		flavor := flavorFor(name, cfg)
		if cfg.Flavor == llm.FlavorUnknown {
			// the provider key may still name a known flavor, so report what won
			want := flavorChoices()
			warnings = append(warnings, Warning{Kind: WarningUnknownFlavor, Provider: name,
				Message: fmt.Sprintf("provider %s: unknown flavor ignored, using %s; want one of %s",
					name, flavor, strings.Join(want, ", "))})
		}
		def := flavorDefaults[flavor]
		dialect := dialectFor(cfg, def.dialect)
		if dialect == llm.DialectUnknown {
			// a wrong dialect is a wrong protocol, so disable rather than guess
			warnings = append(warnings, Warning{Kind: WarningUnsupportedAPI, Provider: name,
				Message: fmt.Sprintf("provider %s: unsupported api, provider disabled; want one of %s",
					name, dialectChoices())})
			continue
		}
		ctx := modelContext{provider: name, dialect: dialect, baseURL: resolveBaseURL(cfg.BaseURL, def.baseURL)}
		entries[name] = cfg
		flavors[name] = flavor
		eras[name] = providerFingerprint(cfg)

		for _, w := range compatWarnings(cfg.Compat, dialect, resolveCaps(def.caps, cfg.Compat).Thinking) {
			warnings = append(warnings, Warning{Kind: WarningCompat, Provider: name,
				Message: "provider " + name + ": " + w})
		}

		var discovered []config.ModelConfig
		var guessed []string // models taking the provider's endpoint in place of their own
		if e, ok := cache[name]; ok {
			discovered = e.Models
		}
		add := cfg.DiscoverAdd
		if add != config.DiscoverAddNone && add != config.DiscoverAddLoaded && add != config.DiscoverAddAll {
			warnings = append(warnings, Warning{Kind: WarningUnknownDiscoverAdd, Provider: name,
				Message: fmt.Sprintf("provider %s: unknown discoverAdd %q; want \"loaded\" or \"all\"", name, add)})
			add = config.DiscoverAddNone
		}
		merged, mw := mergeModels(cfg.Models, discovered, cfg.ModelOverrides, add)
		for _, w := range mw {
			// mergeModels returns model-scoped warnings, so add the provider here
			w.Provider = name
			w.Message = "provider " + name + ": " + w.Message
			warnings = append(warnings, w)
		}
		if len(merged) == 0 {
			warnings = append(warnings, Warning{Kind: WarningNoModels, Provider: name,
				Message: zeroModelsWarning(name, flavor, orBool(def.discover, cfg.Discover))})
		}
		for _, mc := range merged {
			// an empty id names nothing, resolves to nothing and would sort first
			// as a bare provider/ row; drop it wherever it came from
			if mc.ID == "" {
				warnings = append(warnings, Warning{Kind: WarningEmptyModelID, Provider: name,
					Message: "provider " + name + ": empty model id skipped"})
				continue
			}
			if mc.API == llm.DialectUnknown {
				warnings = append(warnings, Warning{Kind: WarningUnsupportedAPI, Provider: name, Model: mc.ID,
					Message: fmt.Sprintf("provider %s model %s: unsupported api, model skipped; want one of %s",
						name, mc.ID, dialectChoices())})
				continue
			}
			modelDialect, _ := modelEndpoint(ctx, mc)
			if guessesEndpoint(def, cfg, mc) {
				guessed = append(guessed, mc.ID)
			}
			// detection refines the format further at adapter build, but no vendor
			// detects to baseten, so config decides whether chatTemplateArgs is read
			base := def.capsFor(modelDialect)
			think := resolveCaps(base, cfg.Compat, mc.Compat).Thinking
			for _, w := range compatWarnings(mc.Compat, modelDialect, think) {
				warnings = append(warnings, Warning{Kind: WarningCompat, Provider: name, Model: mc.ID,
					Message: fmt.Sprintf("provider %s model %s: %s", name, mc.ID, w)})
			}
			for _, w := range midConvoNeedsWarnings(mergeCompat(cfg.Compat, mc.Compat)) {
				warnings = append(warnings, Warning{Kind: WarningCompat, Provider: name, Model: mc.ID,
					Message: fmt.Sprintf("provider %s model %s: %s", name, mc.ID, w)})
			}
			models = append(models, resolveModel(ctx, base, cfg.Compat, mc))
		}
		if len(guessed) > 0 {
			// one warning per provider: every guessed model shares its endpoint and dialect
			warnings = append(warnings, Warning{Kind: WarningEndpointFallback, Provider: name,
				Message: fmt.Sprintf("provider %s: models %s declare neither api nor baseUrl, using the provider's %s endpoint; "+
					"declare both to use a model's own", name, strings.Join(guessed, ", "), dialect)})
		}
	}

	slices.SortFunc(models, func(a, b llm.Model) int {
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	snap := &snapshot{file: f, cache: cache, models: models, entries: entries,
		flavors: flavors, eras: eras}
	snap.byKey = make(map[string]int, len(models))
	snap.byAlias = make(map[string]int, len(models))
	snap.dupAlias = make(map[string]struct{}) // duplicates are the rare case
	dupKeys := make(map[string]struct{})      // one warning per repeated id
	for i, m := range models {
		key := strings.ToLower(m.Key())
		if _, ok := snap.byKey[key]; ok {
			// resolution keeps the last duplicate, so warn once rather than
			// let it collapse silently
			if _, reported := dupKeys[key]; !reported {
				dupKeys[key] = struct{}{}
				warnings = append(warnings, Warning{Kind: WarningOther, Provider: m.Provider, Model: m.ID,
					Message: fmt.Sprintf("model %s is listed more than once; the last entry wins", m.Key())})
			}
		}
		snap.byKey[key] = i
		for _, a := range m.Aliases {
			key := strings.ToLower(a)
			if _, isDup := snap.dupAlias[key]; isDup {
				continue // already reported, never re-add so it cannot silently resolve
			}
			if p, ok := snap.byAlias[key]; ok && p != i {
				delete(snap.byAlias, key)
				snap.dupAlias[key] = struct{}{}
				provider := m.Provider
				if models[p].Provider != provider {
					provider = "" // the two claimants live on different providers
				}
				warnings = append(warnings, Warning{Kind: WarningDuplicateAlias, Provider: provider, Model: key,
					Message: fmt.Sprintf("model alias %q is claimed by both %s and %s; resolving it reports the ambiguity", key, models[p].Key(), m.Key())})
			} else {
				snap.byAlias[key] = i
			}
		}
	}
	keepActive(snap, prev, &warnings)
	return snap, warnings
}

// keepActive resolves the previous active model against the new catalogue:
// still present it is re-pointed onto its rebuilt entry so fresh window and
// capability data take effect, one that left the catalogue keeps serving as-is
// and is reported rather than switched away from.
func keepActive(snap *snapshot, prev *snapshot, warnings *[]Warning) {
	if prev == nil || !prev.hasModel {
		return
	}
	snap.hasModel = true
	if i, ok := snap.byKey[strings.ToLower(prev.active.Key())]; ok {
		snap.active = snap.models[i]
		return
	}
	snap.active = prev.active
	*warnings = append(*warnings, Warning{Kind: WarningOther, Provider: prev.active.Provider, Model: prev.active.ID,
		Message: "active model " + prev.active.Key() + " left the catalogue; keeping it selected"})
}

// dialectChoices lists the api dialects this build speaks, for the warnings that
// name one to set.
func dialectChoices() string {
	return strings.Join([]string{llm.DialectAnthropic.String(), llm.DialectOpenAIResponses.String(),
		llm.DialectOpenAICompletions.String(), llm.DialectMistralConversations.String()}, ", ")
}

// guessesEndpoint reports whether a model under a flavor that serves each model
// on its own endpoint names neither api nor baseUrl while nothing at provider
// scope pins either, so the provider default stands in for its own.
func guessesEndpoint(def flavorDefault, cfg config.ProviderConfig, mc config.ModelConfig) bool {
	return def.modelEndpoints && mc.API == llm.DialectUnset && mc.BaseURL == "" &&
		cfg.API == llm.DialectUnset && cfg.BaseURL == ""
}

// providerFingerprint hashes a provider declaration, so an unchanged re-read keeps
// adapter caches valid while an edited one invalidates them. Marshal is a stable
// form: struct field order is fixed and map keys sort.
func providerFingerprint(cfg config.ProviderConfig) string {
	data, err := json.Marshal(cfg)
	if err != nil { // impossible while every field stays JSON-shaped
		panic("llm: cannot fingerprint provider config: " + err.Error())
	}
	h := fnv.New64a()
	_, _ = h.Write(data)
	return strconv.FormatUint(h.Sum64(), 16)
}

// zeroModelsWarning builds the empty-provider warning, suggesting discovery
// where supported and unset, and always declaring a models array.
func zeroModelsWarning(name string, flavor llm.Flavor, discover bool) string {
	discoverable := wire.Discoverable(flavor)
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
// declares models keeps them all and enriches them from matching ids. add
// admits undeclared discovered entries on top ("loaded" admits resident ones,
// "all" everything), so a server can surface what it is serving now.
func mergeModels(declared, discovered []config.ModelConfig, overrides map[string]config.ModelOverride, add config.DiscoverAdd) ([]config.ModelConfig, []Warning) {
	if len(declared) == 0 {
		return applyOverrides(discovered, overrides)
	}
	warnings := unreachableOverrides(declared, discovered, overrides, add)

	byID := bulk.SliceToIndexBy(func(m config.ModelConfig) string { return m.ID }, discovered)
	declaredIDs := bulk.SliceToSetBy(func(m config.ModelConfig) string { return m.ID }, declared)
	out := make([]config.ModelConfig, 0, len(declared))
	for _, d := range declared {
		if disc, ok := byID[d.ID]; ok {
			d = enrichModel(d, disc)
		}
		out = append(out, d)
	}

	extra := bulk.SliceFilter(func(m config.ModelConfig) bool {
		if _, ok := declaredIDs[m.ID]; ok {
			return false // the declaration wins and is already enriched above
		}
		return addAdmits(add, m)
	}, discovered)
	if len(extra) > 0 {
		var w []Warning
		extra, w = applyOverrides(extra, overrides)
		warnings = append(warnings, w...)
		out = append(out, extra...)
	}
	return out, warnings
}

// applyOverrides layers each matching override onto a copy of the discovered
// list, the override winning. Headers, sampling params and compat merge per key
// rather than replace.
func applyOverrides(discovered []config.ModelConfig, overrides map[string]config.ModelOverride) ([]config.ModelConfig, []Warning) {
	if len(overrides) == 0 {
		return discovered, nil
	}
	out := slices.Clone(discovered)
	var warnings []Warning
	for i, d := range out {
		ov, ok := overrides[d.ID]
		if !ok {
			continue
		}
		out[i] = applyOverride(d, ov)
	}
	return out, warnings
}

// unreachableOverrides names every override a declared model list makes inert, so
// a user is not left wondering why nothing changed. An id that is neither declared
// nor discovered stays silent: discovery is asynchronous, so an id that has not
// arrived yet is not a mistake. With additions on, a discovered id can still land,
// so only a declaration itself makes the override inert.
func unreachableOverrides(declared, discovered []config.ModelConfig, overrides map[string]config.ModelOverride, add config.DiscoverAdd) []Warning {
	if len(overrides) == 0 {
		return nil
	}
	declaredIDs := bulk.SliceToSetBy(func(m config.ModelConfig) string { return m.ID }, declared)
	discoveredIDs := bulk.SliceToSetBy(func(m config.ModelConfig) string { return m.ID }, discovered)

	sortedOverrideKeys := bulk.MapKeysSlice(overrides)
	slices.Sort(sortedOverrideKeys)
	out := make([]Warning, 0, len(sortedOverrideKeys))
	for _, id := range sortedOverrideKeys {
		if _, ok := declaredIDs[id]; ok {
			out = append(out, Warning{Kind: WarningOther, Model: id,
				Message: fmt.Sprintf("modelOverrides %q is also declared in models, the declaration wins", id)})
		} else if add == config.DiscoverAddNone {
			if _, ok := discoveredIDs[id]; ok {
				out = append(out, Warning{Kind: WarningOther, Model: id,
					Message: fmt.Sprintf("modelOverrides %q is not in models and discoverAdd is unset; declare it or set discoverAdd to use the override", id)})
			}
		}
	}
	return out
}

// applyOverride layers a partial override over a discovered entry, the override
// winning. Headers, sampling params and compat merge per key rather than replace.
func applyOverride(mc config.ModelConfig, ov config.ModelOverride) config.ModelConfig {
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
func enrichModel(declared, discovered config.ModelConfig) config.ModelConfig {
	if declared.Name == "" {
		declared.Name = discovered.Name
	}
	if declared.API == llm.DialectUnset {
		declared.API = discovered.API
	}
	if declared.BaseURL == "" {
		declared.BaseURL = discovered.BaseURL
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
func (r *Registry) Load(f config.File, cache map[string]config.CacheEntry) []Warning {
	f, fw := canonicalFile(f)
	cache, cw := canonicalCache(cache)
	snap, warnings := r.rebuild(f, cache, r.live())
	r.apply(snap)
	warnings = append(append(fw, cw...), warnings...)
	warnings = append(warnings, r.activateDefault(f)...)
	r.emitWarnings(warnings)
	return warnings
}

// discoverDefaults fills a discovery call's environment, transport, log hook and
// product string from the registry, so one knob covers discovery and chat.
func (r *Registry) discoverDefaults(opts DiscoverOptions) DiscoverOptions {
	if opts.Env == nil {
		opts.Env = r.env
	}
	if opts.Transport == nil {
		opts.Transport = r.transport
	}
	if opts.Log == nil {
		opts.Log = r.log
	}
	if opts.UserAgent == "" {
		opts.UserAgent = r.userAgent
	}
	return opts
}

// Probe runs ProbeProvider with the registry's environment and product string.
func (r *Registry) Probe(ctx context.Context, name string, cfg config.ProviderConfig, opts DiscoverOptions) (config.CacheEntry, error) {
	return ProbeProvider(ctx, name, cfg, r.discoverDefaults(opts))
}

// ProbeAll runs the package ProbeAll with the registry's environment and
// product string.
func (r *Registry) ProbeAll(ctx context.Context, cfg config.ProviderConfig, opts DiscoverOptions) (config.CacheEntry, error) {
	return ProbeAll(ctx, cfg, r.discoverDefaults(opts))
}

// Refresh runs discovery and rebuilds the model list from the result, returning
// the updated cache to persist and any warnings. The returned cache is the
// registry's own view: marshal it, never edit it.
//
// It never blocks startup: callers run it in the background and the registry
// swaps under its lock when it finishes. The active model keeps serving across
// a refresh: still present gains its rebuilt entry, one that left the catalogue
// is reported through warnings rather than switched away from.
func (r *Registry) Refresh(ctx context.Context, opts DiscoverOptions) (map[string]config.CacheEntry, []Warning) {
	opts = r.discoverDefaults(opts)
	opts.OnWarning = nil // the combined slice is emitted once below
	prev := r.live()

	cache, warnings := Discover(ctx, prev.file, prev.cache, opts)

	// a concurrent SetFile or switch governs: rebuild against the snapshot live
	// now, not the one discovery probed, and install only if it still is, so an
	// edit landing mid-pass is never reverted and a switch is never stomped
	var snap *snapshot
	var w []Warning
	for {
		now := r.live()
		snap, w = r.rebuild(now.file, cache, now)
		if r.applyFrom(now, snap) {
			break
		}
	}
	warnings = append(warnings, w...)

	r.emitWarnings(warnings)
	return cache, warnings
}

// DiscoverTimeout bounds a background discovery pass, so an unreachable
// endpoint cannot leave it running for the life of the process.
const DiscoverTimeout = 30 * time.Second

// SetFile installs a new models.json view, rebuilding the catalogue against the
// existing discovery cache and keeping the active model when it still resolves.
// Warnings report providers the new file cannot serve.
func (r *Registry) SetFile(f config.File) []Warning {
	f, fw := canonicalFile(f)
	prev := r.live()
	snap, warnings := r.rebuild(f, prev.cache, prev)
	r.apply(snap)
	warnings = append(fw, warnings...)
	r.emitWarnings(warnings)
	return warnings
}

// Models returns every known model as independent copies, sorted by provider
// then id.
func (r *Registry) Models() []llm.Model {
	s := r.live()
	out := slices.Clone(s.models)
	for i := range out {
		out[i] = out[i].Clone()
	}
	return out
}

// Active returns an independent copy of the model requests default to.
func (r *Registry) Active() llm.Model {
	return r.live().active.Clone()
}

// SetActive changes the model requests default to. m must come from this
// registry (Resolve, Models or Active): callers validate, as the reload path
// does, rather than SetActive rejecting unknown models. What is stored is a
// deep copy, so a later edit of the caller's value cannot reach the catalogue.
func (r *Registry) SetActive(m llm.Model) {
	r.mu.Lock()
	defer r.mu.Unlock()

	s := *r.snap // the maps and slice are shared read-only
	s.active = m.Clone()
	s.hasModel = true
	r.snap = &s
}

// Resolve returns an independent copy of the model named by an alias, a
// provider/id pair, a bare id or a unique id suffix. An ambiguous name is an
// error rather than a coin flip.
func (r *Registry) Resolve(name string) (llm.Model, error) {
	s := r.live()

	q := strings.ToLower(strings.TrimSpace(name))
	if q == "" {
		return llm.Model{}, llm.ErrUnknownModel
	}
	if _, ok := s.dupAlias[q]; ok {
		// a duplicated alias is never resolved silently, matching the ambiguity rule
		return llm.Model{}, &llm.ErrAmbiguousModel{Name: name, Candidates: aliasCandidates(s.models, q)}
	}
	if i, ok := s.byAlias[q]; ok {
		return s.models[i].Clone(), nil
	}
	if i, ok := s.byKey[q]; ok {
		return s.models[i].Clone(), nil
	}
	for _, match := range []func(llm.Model) bool{
		func(m llm.Model) bool { return strings.EqualFold(m.ID, q) },
		func(m llm.Model) bool { return strings.HasSuffix(strings.ToLower(m.ID), q) },
		func(m llm.Model) bool { return strings.Contains(strings.ToLower(m.Key()), q) },
		func(m llm.Model) bool { return strings.Contains(strings.ToLower(m.Name), q) },
	} {
		found, err := unique(s.models, match, name)
		if err != nil {
			return llm.Model{}, err
		} else if found != nil {
			return found.Clone(), nil
		}
	}
	return llm.Model{}, llm.ErrUnknownModel
}

// ResolveExact returns an independent copy of the model whose declared id or
// alias matches name exactly. None of Resolve's suffix and substring fallbacks
// apply, so a configured name binds what it says. An unknown name reports
// ErrUnknownModel, and a duplicate alias reports ErrAmbiguousModel naming the
// candidates, as Resolve does.
func (r *Registry) ResolveExact(name string) (llm.Model, error) {
	s := r.live()

	q := strings.ToLower(strings.TrimSpace(name))
	if q == "" {
		return llm.Model{}, llm.ErrUnknownModel
	}
	if _, ok := s.dupAlias[q]; ok {
		return llm.Model{}, &llm.ErrAmbiguousModel{Name: name, Candidates: aliasCandidates(s.models, q)}
	}
	if i, ok := s.byAlias[q]; ok {
		return s.models[i].Clone(), nil
	}
	if i, ok := s.byKey[q]; ok {
		return s.models[i].Clone(), nil
	}
	// a bare id is exact too, and a duplicated one is ambiguous rather than a coin flip
	return resolveExactID(s.models, name)
}

// resolveExactID matches a declared model id exactly, case-insensitive and
// trimmed, reporting ambiguity rather than picking the first duplicate. The
// returned model is an independent copy.
func resolveExactID(models []llm.Model, name string) (llm.Model, error) {
	q := strings.ToLower(strings.TrimSpace(name))
	if q == "" {
		return llm.Model{}, llm.ErrUnknownModel
	}
	found, err := unique(models, func(m llm.Model) bool { return strings.EqualFold(m.ID, q) }, name)
	if err != nil {
		return llm.Model{}, err
	}
	if found != nil {
		return found.Clone(), nil
	}
	return llm.Model{}, llm.ErrUnknownModel
}

// aliasCandidates returns the key of every model listing an alias equal to q,
// sorted by provider then id.
func aliasCandidates(models []llm.Model, q string) []string {
	hits := bulk.SliceFilter(func(m llm.Model) bool {
		return slices.ContainsFunc(m.Aliases, func(a string) bool { return strings.EqualFold(a, q) })
	}, models)
	out := make([]string, len(hits))
	for i, m := range hits {
		out[i] = m.Key()
	}
	return out
}

// unique returns the single model matching pred, nil when none match, or an
// error naming the candidates when several do.
func unique(models []llm.Model, pred func(llm.Model) bool, name string) (*llm.Model, error) {
	// expected length is one; several matches are the error path
	hits := bulk.SliceFilter(pred, models)
	switch len(hits) {
	case 0:
		return nil, nil
	case 1:
		return &hits[0], nil
	default:
		candidates := make([]string, len(hits))
		for i, m := range hits {
			candidates[i] = m.Key()
		}
		return nil, &llm.ErrAmbiguousModel{Name: name, Candidates: candidates}
	}
}

// modelByKey returns the model whose Key equals key exactly, false when the
// catalogue no longer lists it. Unlike Resolve it never falls back to a
// partial match, which is what a holder bound to one model needs.
func (r *Registry) modelByKey(key string) (llm.Model, bool) {
	s := r.live()

	i, ok := s.byKey[strings.ToLower(key)]
	if !ok {
		return llm.Model{}, false
	}
	return s.models[i], true
}

// ProviderConfigFor returns the configuration and flavor serving a model as an
// independent deep copy, so a caller may edit it without reaching the registry.
func (r *Registry) ProviderConfigFor(m llm.Model) (config.ProviderConfig, llm.Flavor, bool) {
	return r.live().configFor(m)
}

// configFor is the snapshot's provider entry for m as a deep copy, so a caller
// reading it beside other snapshot fields sees one consistent view.
func (s *snapshot) configFor(m llm.Model) (config.ProviderConfig, llm.Flavor, bool) {
	cfg, ok := s.entries[m.Provider]
	if !ok {
		return config.ProviderConfig{}, s.flavors[m.Provider], false
	}
	return cfg.Clone(), s.flavors[m.Provider], true
}

// ProviderNames returns every configured provider name, sorted.
func (r *Registry) ProviderNames() []string {
	s := r.live()

	out := bulk.MapKeysSlice(s.entries)
	slices.Sort(out)
	return out
}
