package app

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// proxyTools is agentic.ProxyTools over the inventory and one policy batch.
type proxyTools struct {
	inv *inventory.Service
	pol *policy.Service
}

// proxyEntry is one request of the batch: the connect of resource (pin nil)
// or the call of the tool of pin with classes.
type proxyEntry struct {
	resource string
	pin      *inventory.ToolPin
	classes  []string
}

// ListProxyTools lists the approved tools of the mcp resources that the
// agent of run principal p (with its sponsor) may connect to, by resource
// and name. A tool is listed when a call without arguments is visible
// (mcp.ToolVisible); it requires an approval when that call is denied with
// the approval obligation. A tool whose proxy name would be invalid is left
// out.
func (a proxyTools) ListProxyTools(ctx context.Context, p principal.Principal) ([]agentic.ProxyTool, error) {
	rs, err := a.inv.List(ctx, p.OrgID, nil)
	if err != nil {
		return nil, err
	}
	pins, err := a.inv.ApprovedToolPins(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	base := policy.Request{UserID: p.UserID, AgentID: p.AgentID, RunID: p.RunID, Kind: string(connector.KindStream),
		IP: clientip.From(ctx)}
	es, reqs := proxyRequests(base, rs, pins)
	ds, err := a.pol.AuthorizeBatch(ctx, p.OrgID, reqs)
	if err != nil {
		return nil, err
	}
	return visibleTools(es, ds), nil
}

// proxyRequests are the connect request of each mcp resource of rs, each
// followed by the call requests of its approved pins.
func proxyRequests(base policy.Request, rs []inventory.Resource, pins []inventory.ToolPin) ([]proxyEntry, []policy.Request) {
	byResource := map[uuid.UUID][]inventory.ToolPin{}
	for _, pin := range pins {
		byResource[pin.ResourceID] = append(byResource[pin.ResourceID], pin)
	}
	var es []proxyEntry
	var reqs []policy.Request
	for _, r := range rs {
		cfg, ok := r.Config.(*mcpv1.Config)
		if r.Type != mcp.TypeName || !ok {
			continue
		}
		connect := base
		connect.ResourceID, connect.Action = r.ID, "mcp.connect"
		es, reqs = append(es, proxyEntry{resource: r.Name}), append(reqs, connect)
		for _, pin := range byResource[r.ID] {
			if _, ok := mcp.ProxyToolName(r.Name, pin.Tool); !ok {
				continue
			}
			call := connect
			call.Action, call.Tool, call.Command = "mcp.call", pin.Tool, pin.Tool // Command: the call's text, as the gateway decides it
			call.Classes = mcp.Classes(cfg, pin.Tool, pin.ReadOnlyHint)
			es, reqs = append(es, proxyEntry{resource: r.Name, pin: &pin, classes: call.Classes}), append(reqs, call)
		}
	}
	return es, reqs
}

// visibleTools are the visible tools of the resources whose connect ds
// allows, by resource and name.
func visibleTools(es []proxyEntry, ds []policy.Decision) []agentic.ProxyTool {
	var out []agentic.ProxyTool
	connected := false
	for i, e := range es {
		d := ds[i]
		switch {
		case e.pin == nil:
			connected = d.Allow
		case connected && mcp.ToolVisible(d.Allow, d.Obligations, d.Reasons):
			out = append(out, agentic.ProxyTool{Resource: e.resource, Name: e.pin.Tool, Description: e.pin.Description,
				InputSchema: e.pin.InputSchema, Classes: e.classes,
				RequiresApproval: !d.Allow && slices.Contains(d.Obligations, policy.ObligationApproval)})
		}
	}
	slices.SortFunc(out, func(x, y agentic.ProxyTool) int {
		return cmp.Or(cmp.Compare(x.Resource, y.Resource), cmp.Compare(x.Name, y.Name))
	})
	return out
}
