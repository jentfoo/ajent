package registry

import (
	"context"
	"errors"
	"fmt"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// NewClient binds the model named by id on the one provider cfg describes.
// id must match a Models entry exactly, case-insensitive and trimmed like
// ResolveExact's bare-id path; a duplicate bare id reports ErrAmbiguousModel
// and an alias never binds. Construction performs no I/O; an unknown id, a
// provider the registry disabled, a missing key or a missing base URL fail
// here. Warnings name configuration the registry adjusted.
func NewClient(name string, cfg config.ProviderConfig, id string, opts RegistryOptions) (*Client, []Warning, error) {
	reg, warnings := NewRegistry(config.File{Providers: map[string]config.ProviderConfig{name: cfg}}, nil, opts)
	m, err := resolveExactID(reg.live().models, id)
	if err != nil {
		if errors.Is(err, llm.ErrUnknownModel) {
			return nil, warnings, fmt.Errorf("%w: provider %s has no model %q", err, name, id)
		}
		return nil, warnings, err // ambiguity keeps its candidate list
	}
	c, err := NewProviders(reg).Client(m)
	return c, warnings, err
}

// Client is one model bound to the provider serving it. llm.Stream and Complete
// overwrite req.Model, so callers pick a client instead of naming a model per
// request. It satisfies llm.Provider and llm.Counter; CountTokens returns
// llm.ErrNoTokenizer when the endpoint cannot count.
//
// A Client is safe for concurrent use: Stream, Complete and CountTokens may be
// called from multiple goroutines at once.
type Client struct {
	providers *Providers
	model     llm.Model
}

var (
	_ llm.Provider = (*Client)(nil)
	_ llm.Counter  = (*Client)(nil)
)

// Name returns the bound provider's name, so a Client is an llm.Provider.
func (c *Client) Name() string { return c.current().Provider }

// Client returns m bound to its provider. The provider is built here, so an
// unknown provider, a missing key or a missing base URL fails at construction
// rather than on the first call. Each call re-resolves m through the registry
// and its adapter through Providers, so an edited models file reaches a client
// held across the edit, and a model that left the catalogue keeps serving its
// bound definition.
func (p *Providers) Client(m llm.Model) (*Client, error) {
	c := &Client{providers: p, model: m}
	if _, _, err := c.resolve(); err != nil {
		return nil, err
	}
	return c, nil
}

// Model returns an independent copy of the bound model as the registry
// currently defines it, so a caller may edit it without affecting the
// catalogue, for estimation keys and analytics.
func (c *Client) Model() llm.Model { return c.current().Clone() }

// Stream is the bound provider's stream with req.Model filled in. Safe to call
// from multiple goroutines at once.
func (c *Client) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	m, p, err := c.resolve()
	if err != nil {
		return nil, err
	}
	req.Model = m
	return p.Stream(ctx, req)
}

// Complete is the package Complete over the bound provider, req.Model filled
// in. Safe to call from multiple goroutines at once.
func (c *Client) Complete(ctx context.Context, req llm.Request) (llm.Completion, error) {
	m, p, err := c.resolve()
	if err != nil {
		return llm.Completion{}, err
	}
	req.Model = m
	return llm.Complete(ctx, p, req)
}

// CountTokens returns the bound provider's exact input count when it implements
// llm.Counter, and ErrNoTokenizer otherwise. req.Model is filled in like
// Complete does. Safe to call from multiple goroutines at once.
func (c *Client) CountTokens(ctx context.Context, req llm.Request) (int, error) {
	m, p, err := c.resolve()
	if err != nil {
		return 0, err
	}
	req.Model = m
	counter, ok := p.(llm.Counter)
	if !ok {
		return 0, llm.ErrNoTokenizer
	}
	return counter.CountTokens(ctx, req)
}

// resolve returns the bound model as the registry defines it now, beside the
// provider serving it.
func (c *Client) resolve() (llm.Model, llm.Provider, error) {
	m := c.current()
	p, err := c.providers.ProviderFor(m)
	return m, p, err
}

// current returns the bound model as the registry holds it, so an edited
// models file reaches the client. One that left the catalogue keeps its bound
// definition, as the registry's active pointer does.
func (c *Client) current() llm.Model {
	if m, ok := c.providers.reg.modelByKey(c.model.Key()); ok {
		return m
	}
	return c.model
}
