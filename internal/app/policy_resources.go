package app

import (
	"context"
	"slices"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/policy"
)

// policyResources is the inventory as a policy.ResourceSource.
type policyResources struct{ inv *inventory.Service }

func (p policyResources) PolicyResources(ctx context.Context, orgID uuid.UUID) ([]policy.SnapshotResource, error) {
	rs, err := p.inv.List(ctx, orgID, nil)
	if err != nil {
		return nil, err
	}
	out := make([]policy.SnapshotResource, len(rs))
	for i, r := range rs {
		out[i] = policy.SnapshotResource{ID: r.ID, Name: r.Name, Type: r.Type, Labels: r.Labels, Host: endpointHost(r),
			AgentReadonly: r.AgentReadonlyStatus == "ok"}
		if c, ok := r.Config.(databaseConfig); ok {
			out[i].Database = c.GetDatabase()
		}
		if c, ok := r.Config.(secretTablesConfig); ok {
			out[i].SecretTables = c.GetSecretTables()
		}
		if c, ok := r.Config.(*sitev1.Config); ok {
			preset, _ := site.PresetOf(c)
			out[i].Preset, out[i].ApprovalClasses = c.GetPreset(), slices.Clone(preset.Approval)
		}
	}
	return out, nil
}

// databaseConfig is the config of a type with a default database.
type databaseConfig interface{ GetDatabase() string }

// secretTablesConfig is the config of a type with secret table globs; a
// type may have them without a database (mongodb, elasticsearch).
type secretTablesConfig interface{ GetSecretTables() []string }

// endpointHost is the host of the endpoint of r; "" when its type has none
// or its config is not decoded.
func endpointHost(r inventory.Resource) string {
	t, ok := connector.Lookup(r.Type)
	if !ok || t.Endpoint == nil || r.Config == nil {
		return ""
	}
	return t.Endpoint(r.Config).Host
}
