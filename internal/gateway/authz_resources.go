package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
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

// Resource is a resource of the pool as the snapshot lists it.
type Resource struct {
	ID                       uuid.UUID
	Name, Type               string
	Config                   []byte        // protojson of the connector config
	IdleTimeout, MaxDuration time.Duration // 0: the gateway's Config values
	HostKeySHA256            string        // fingerprint of the pinned target host key; empty: none
	AgentReadonly            string        // check status of the agent_readonly credential; "": an older server
	ConfigVersion            int64         // updated_at in microseconds of the configuration (GetProbeCredential)
}

// Endpoint is where a stream or datagram of the resource may connect, from its
// config; false means the type has none (or is unknown here).
func (r Resource) Endpoint() (connector.Endpoint, bool, error) {
	t, ok := connector.Lookup(r.Type)
	if !ok {
		return connector.Endpoint{}, false, nil
	}
	return t.EndpointOf(r.Config)
}
