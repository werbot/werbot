package gateway

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// MCPTool is one tool an mcp upstream lists, as the gateway reports it: Hash
// is the SHA-256 of its description, canonical input schema and, with
// trust_annotations, canonical annotations.
type MCPTool struct {
	Name         string
	Hash         [32]byte
	Description  string
	InputSchema  json.RawMessage
	ReadOnlyHint bool
}

// MCPToolPin is the pinned version of a tool: a call is served only while
// Status is "approved" and the upstream's hash equals Hash.
type MCPToolPin struct {
	Tool   string
	Hash   [32]byte
	Status string
}

// compileMCPToolPins indexes the snapshot's pins by resource and tool.
func compileMCPToolPins(ps []*gatewayv1.MCPToolPin) (map[uuid.UUID]map[string]MCPToolPin, error) {
	out := make(map[uuid.UUID]map[string]MCPToolPin)
	for _, p := range ps {
		id, err := uuid.Parse(p.GetResourceId())
		if err != nil || len(p.GetHash()) != 32 {
			return nil, fmt.Errorf("snapshot mcp tool pin %q: invalid resource id or hash", p.GetTool())
		}
		if out[id] == nil {
			out[id] = make(map[string]MCPToolPin)
		}
		out[id][p.GetTool()] = MCPToolPin{Tool: p.GetTool(), Hash: [32]byte(p.GetHash()), Status: p.GetStatus()}
	}
	return out, nil
}

// MCPToolPin is the pin of tool of the mcp resource resourceID in the
// snapshot; false when it has none.
func (p *Policy) MCPToolPin(resourceID uuid.UUID, tool string) (MCPToolPin, bool) {
	if p == nil {
		return MCPToolPin{}, false
	}
	pin, ok := p.mcpPins[resourceID][tool]
	return pin, ok
}
