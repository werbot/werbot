package identity

import (
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/werbot/werbot/sdk"
)

// connectorKind is the form of a connector kind: a URL path segment.
var connectorKind = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Connectors are the external login kinds of the modules by Kind. Modules
// fill it in Init, before the server serves; it is read-only afterwards.
type Connectors struct {
	byKind map[string]sdk.AuthConnector
}

// NewConnectors returns an empty registry.
func NewConnectors() *Connectors {
	return &Connectors{byKind: map[string]sdk.AuthConnector{}}
}

// Add registers a under a.Kind(). It refuses an invalid kind, the core kinds
// "oidc" and "password", and a kind already added.
func (c *Connectors) Add(a sdk.AuthConnector) error {
	k := a.Kind()
	switch {
	case !connectorKind.MatchString(k):
		return fmt.Errorf("sdk: invalid auth connector kind %q", k)
	case k == "oidc" || k == "password":
		return fmt.Errorf("sdk: reserved auth connector kind %q", k)
	case c.byKind[k] != nil:
		return fmt.Errorf("sdk: duplicate auth connector %q", k)
	}
	c.byKind[k] = a
	return nil
}

// Get returns the connector of kind.
func (c *Connectors) Get(kind string) (sdk.AuthConnector, bool) {
	a, ok := c.byKind[kind]
	return a, ok
}

// All returns the connectors sorted by Kind.
func (c *Connectors) All() []sdk.AuthConnector {
	out := make([]sdk.AuthConnector, 0, len(c.byKind))
	for _, k := range slices.Sorted(maps.Keys(c.byKind)) {
		out = append(out, c.byKind[k])
	}
	return out
}
