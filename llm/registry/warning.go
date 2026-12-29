package registry

// WarningKind classifies a Warning, so a harness can act on one without matching
// its text.
type WarningKind uint8

const (
	// WarningOther is the catch-all for a warning not yet given its own kind.
	WarningOther WarningKind = iota
	// WarningDefaultModelUnknown means the configured default model resolves to nothing.
	WarningDefaultModelUnknown
	// WarningUnknownFlavor means a configured flavor name was ignored and the
	// default flavor used.
	WarningUnknownFlavor
	// WarningUnsupportedAPI names an api dialect this build cannot speak. At provider
	// scope the provider was disabled entirely, so the next Resolve fails with
	// llm.ErrUnknownModel. At model scope only that model was skipped.
	WarningUnsupportedAPI
	// WarningCompat covers a compat block that was adjusted, collapsed or is not
	// honored by the model's dialect.
	WarningCompat
	// WarningUnknownDiscoverAdd means the discoverAdd value is not a known spelling.
	WarningUnknownDiscoverAdd
	// WarningNoModels means the provider has no models after merging declarations
	// and discovery.
	WarningNoModels
	// WarningEmptyModelID means a model entry with an empty id was skipped.
	WarningEmptyModelID
	// WarningDuplicateAlias means an alias is claimed by two models, so resolving it
	// reports the ambiguity.
	WarningDuplicateAlias
	// WarningDiscoveryFailed means a discovery pass failed for the provider and any
	// cached entries were kept.
	WarningDiscoveryFailed
	// WarningEndpointFallback means a model under a flavor that serves each model
	// on its own endpoint declared neither api nor baseUrl, so the provider
	// default stands in for its own.
	WarningEndpointFallback
)

var warningKindNames = map[WarningKind]string{
	WarningOther:               "other",
	WarningDefaultModelUnknown: "default_model_unknown",
	WarningUnknownFlavor:       "unknown_flavor",
	WarningUnsupportedAPI:      "unsupported_api",
	WarningCompat:              "compat",
	WarningUnknownDiscoverAdd:  "unknown_discover_add",
	WarningNoModels:            "no_models",
	WarningEmptyModelID:        "empty_model_id",
	WarningDuplicateAlias:      "duplicate_alias",
	WarningDiscoveryFailed:     "discovery_failed",
	WarningEndpointFallback:    "endpoint_fallback",
}

// String returns the stable name of the kind, used in logs and metrics.
func (k WarningKind) String() string {
	if s, ok := warningKindNames[k]; ok {
		return s
	}
	return "unknown"
}

// Warning reports configuration the registry adjusted, collapsed or skipped.
// Warnings are never fatal, but some mean a provider or model is gone: surface
// them even for an in-memory config, where a swallowed warning turns into a
// later resolve error with the cause gone.
type Warning struct {
	Kind WarningKind
	// Provider is the provider entry the warning names, empty at file scope.
	Provider string
	// Model is the model id or alias involved, empty at provider scope.
	Model string
	// Message is the display-ready text, starting with the scope it names.
	Message string
}

// String returns the display-ready message, so a logger that printed the
// registry's earlier string slice keeps its output byte for byte.
func (w Warning) String() string { return w.Message }
