package secrets

import (
	"slices"
	"sync"
)

var (
	mu        sync.RWMutex
	providers = map[string]Provider{} // by Kind
	schemes   = map[string]Provider{} // providers with Describer, by Scheme
)

// Register adds p to the registry, normally from an init func. It panics on a
// nil provider, an empty Kind or a Kind that is already registered, and for a
// Describer on an empty Scheme or a Scheme that is already registered.
func Register(p Provider) {
	if p == nil {
		panic("secrets: nil provider")
	}
	kind := p.Kind()
	if kind == "" {
		panic("secrets: provider with empty kind")
	}
	scheme := ""
	if d, ok := p.(Describer); ok {
		if scheme = d.Scheme(); scheme == "" {
			panic(`secrets: provider "` + kind + `" has an empty scheme`)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := providers[kind]; ok {
		panic(`secrets: provider "` + kind + `" already registered`)
	}
	if _, ok := schemes[scheme]; ok && scheme != "" {
		panic(`secrets: scheme "` + scheme + `" already registered`)
	}
	providers[kind] = p
	if scheme != "" {
		schemes[scheme] = p
	}
}

// Lookup returns the provider registered for kind.
func Lookup(kind string) (Provider, bool) {
	mu.RLock()
	defer mu.RUnlock()
	p, ok := providers[kind]
	return p, ok
}

// LookupScheme returns the provider with Describer registered for scheme.
func LookupScheme(scheme string) (Provider, bool) {
	mu.RLock()
	defer mu.RUnlock()
	p, ok := schemes[scheme]
	return p, ok
}

// Kinds returns the providers with Describer, ordered by Kind.
func Kinds() []Provider {
	mu.RLock()
	defer mu.RUnlock()
	kinds := make([]string, 0, len(schemes))
	for _, p := range schemes {
		kinds = append(kinds, p.Kind())
	}
	slices.Sort(kinds)
	out := make([]Provider, len(kinds))
	for i, k := range kinds {
		out[i] = providers[k]
	}
	return out
}
