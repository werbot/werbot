package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/inventory"
)

// poolToolPins are the tool pins of the mcp resources pool gatewayID serves,
// by resource and tool, for its snapshot.
func poolToolPins(ctx context.Context, inv *inventory.Service, orgID, gatewayID uuid.UUID) ([]*gatewayv1.MCPToolPin, error) {
	pins, err := inv.SnapshotToolPins(ctx, orgID, gatewayID)
	if err != nil {
		return nil, err
	}
	return wirePins(pins), nil
}

func wirePins(pins []inventory.ToolPin) []*gatewayv1.MCPToolPin {
	out := make([]*gatewayv1.MCPToolPin, len(pins))
	for i, p := range pins {
		out[i] = &gatewayv1.MCPToolPin{ResourceId: p.ResourceID.String(), Tool: p.Tool, Hash: p.Hash, Status: p.Status}
	}
	return out
}

// tunnelMCPTools is the inventory as tunnel.MCPTools.
type tunnelMCPTools struct{ inv *inventory.Service }

func (m tunnelMCPTools) ReportMCPTools(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID, tools []*gatewayv1.MCPTool) ([]*gatewayv1.MCPToolPin, error) {
	in := make([]inventory.ToolReport, len(tools))
	for i, t := range tools {
		in[i] = inventory.ToolReport{Name: t.GetName(), Hash: t.GetHash(), Description: t.GetDescription(),
			InputSchema: json.RawMessage(t.GetInputSchemaJson()), ReadOnlyHint: t.GetReadOnlyHint()}
	}
	pins, err := m.inv.ReportMCPTools(ctx, orgID, gatewayID, resourceID, in)
	if err != nil {
		return nil, err
	}
	return wirePins(pins), nil
}
