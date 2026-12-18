package gateway

import (
	"encoding/json"
	"slices"
)

// AppRoute is the resource of the snapshot a request for the application
// label reaches: one whose gateway connector serves KindHTTP and whose slug
// (config "slug"), else name, is label. The caller lowercases the host label.
func (p *Policy) AppRoute(label string) (Resource, bool) {
	r, ok := p.apps[label]
	return r, ok
}

// appRoutes are the KindHTTP resources of a snapshot by their label, built
// once when it compiles.
func appRoutes(rs []Resource) map[string]Resource {
	out := map[string]Resource{}
	for _, r := range rs {
		if c, ok := LookupConnector(r.Type); ok && slices.Contains(c.Kinds(), KindHTTP) {
			out[routeLabel(r)] = r
		}
	}
	return out
}

// routeLabel is the label of r under the apps domain: its slug, else its name.
func routeLabel(r Resource) string {
	var c struct {
		Slug string `json:"slug"`
	}
	if json.Unmarshal(r.Config, &c) == nil && c.Slug != "" {
		return c.Slug
	}
	return r.Name
}
