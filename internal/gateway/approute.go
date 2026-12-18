package gateway

import (
	"encoding/json"
	"slices"
)

// AppRoute is the resource of the snapshot a request for the application
// label reaches: one whose gateway connector serves KindHTTP and whose slug
// (config "slug"), else name, is label. The caller lowercases the host label.
func (p *Policy) AppRoute(label string) (Resource, bool) {
	if label == "" {
		return Resource{}, false
	}
	for _, r := range p.resources {
		if c, ok := LookupConnector(r.Type); ok && slices.Contains(c.Kinds(), KindHTTP) && routeLabel(r) == label {
			return r, true
		}
	}
	return Resource{}, false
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
