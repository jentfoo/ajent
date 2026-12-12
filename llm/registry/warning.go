package registry

// WarningKind classifies a Warning, so a harness can act on one without matching
// its text.
type WarningKind uint8

const (
	// Other is the catch-all for a warning not yet given its own kind.
	Other WarningKind = iota
	// DefaultModelUnknown means the configured default model resolves to nothing.
	DefaultModelUnknown
	// UnknownFlavor means a configured flavor name was ignored and the dialect
	// default used.
	UnknownFlavor
	// UnsupportedAPI names an api dialect this build cannot speak. At provider
	// scope the provider was disabled entirely, so the next Resolve fails with
	// llm.ErrUnknownModel; at model scope only that model was skipped.
	UnsupportedAPI
	// Compat covers a compat block that was adjusted, collapsed or is not
	// honored by the model's dialect.
	Compat
	// UnknownDiscoverAdd means the discoverAdd value is not a known spelling.
	UnknownDiscoverAdd
	// NoModels means the provider lists no models and discovery is not opted in.
	NoModels
	// EmptyModelID means a model entry with an empty id was skipped.
	EmptyModelID
	// DuplicateAlias means an alias is claimed by two models, so resolving it
	// reports the ambiguity.
	DuplicateAlias
	// DiscoveryFailed means a discovery pass failed for the provider and any
	// cached entries were kept.
	DiscoveryFailed
)

var warningKindNames = map[WarningKind]string{
	Other:               "other",
	DefaultModelUnknown: "default_model_unknown",
	UnknownFlavor:       "unknown_flavor",
	UnsupportedAPI:      "unsupported_api",
	Compat:              "compat",
	UnknownDiscoverAdd:  "unknown_discover_add",
	NoModels:            "no_models",
	EmptyModelID:        "empty_model_id",
	DuplicateAlias:      "duplicate_alias",
	DiscoveryFailed:     "discovery_failed",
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
