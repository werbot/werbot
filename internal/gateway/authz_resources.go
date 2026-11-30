package gateway

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// compileResources parses the snapshot's resources, sorted by their unique names.
func compileResources(rs []*gatewayv1.Resource) ([]Resource, error) {
	var out []Resource
	for _, r := range rs {
		id, err := uuid.Parse(r.GetId())
		if err != nil {
			return nil, fmt.Errorf("snapshot resource %q: invalid id", r.GetName())
		}
		out = append(out, Resource{ID: id, Name: r.GetName(), Type: r.GetType(), Config: r.GetConfigJson(),
			IdleTimeout: max(r.GetIdleTimeout().AsDuration(), 0), MaxDuration: max(r.GetMaxDuration().AsDuration(), 0),
			HostKeySHA256: r.GetHostKeySha256(), AgentReadonly: r.GetAgentReadonlyStatus(), ConfigVersion: r.GetConfigVersion()})
	}
	slices.SortFunc(out, func(a, b Resource) int { return cmp.Compare(a.Name, b.Name) })
	for i := 1; i < len(out); i++ {
		if out[i].Name == out[i-1].Name {
			return nil, fmt.Errorf("snapshot resource %q: duplicate name", out[i].Name)
		}
	}
	return out, nil
}
