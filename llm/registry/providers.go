package registry

import (
	"fmt"
	"sync"

	"github.com/jentfoo/ajent/llm"
)

// Providers caches one llm.Provider per endpoint and config era, so /model
// switching never rebuilds an adapter while an edited models.json does. Era-keyed
// entries are never evicted, and each edit strands only its adapters. It keeps the
// registry out of front ends' reach. Every adapter it builds carries the
// registry's environment, transport, log hook and product string.
//
// A Providers is safe for concurrent use: ProviderFor may be called from
// multiple goroutines at once.
type Providers struct {
	reg *Registry

	mu sync.Mutex
	m  map[string]llm.Provider
}

// NewProviders returns a provider cache backed by reg.
func NewProviders(reg *Registry) *Providers {
	return &Providers{reg: reg, m: make(map[string]llm.Provider)}
}

// ProviderFor returns the cached provider serving m, building it once.
func (c *Providers) ProviderFor(m llm.Model) (llm.Provider, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// one snapshot serves the key and the config, so an adapter is never built
	// from a declaration other than the era its cache key names
	s := c.reg.live()
	// dialect and baseURL split adapters within a provider; the era rebuilds one
	// after an edited models.json, e.g. a rotated credential
	key := m.Provider + "\x00" + m.Caps.Dialect.String() + "\x00" + m.BaseURL + "\x00" +
		s.eras[m.Provider]
	if p, ok := c.m[key]; ok {
		return p, nil
	}
	cfg, flavor, ok := s.configFor(m)
	if !ok {
		return nil, fmt.Errorf("%w: %s", llm.ErrNoProvider, m.Key())
	}
	p, _, err := NewProvider(m.Provider, cfg, flavor, ProviderOptions{
		Dialect: m.Caps.Dialect, BaseURL: m.BaseURL,
		Env: c.reg.env, Transport: c.reg.transport, Log: c.reg.log, UserAgent: c.reg.userAgent,
	})
	if err != nil {
		return nil, err
	}
	c.m[key] = p
	return p, nil
}
