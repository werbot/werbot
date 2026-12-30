package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector/mcp"
)

// Bounds of one ReportMCPTools request: the server's request rules and,
// with room for the envelope, its 4 MiB read limit.
const (
	maxReportTools = 1000
	maxReportBytes = 3 << 20
	maxToolText    = 64 << 10
)

// ReportMCPTools reports the tools that session sessionID listed on mcp resource
// resourceID and returns
// their pins. A tool the server would refuse (name, text bounds, a schema
// that is not a JSON object) is left out: it gets no pin, so it stays
// hidden. The rest go in batches that fit one request.
func (c *tunnelClient) ReportMCPTools(ctx context.Context, sessionID, resourceID uuid.UUID, tools []MCPTool) ([]MCPToolPin, error) {
	var out []MCPToolPin
	for _, batch := range reportBatches(tools) {
		pins, err := c.reportMCPTools(ctx, sessionID, resourceID, batch)
		if err != nil {
			return nil, err
		}
		out = append(out, pins...)
	}
	return out, nil
}

func (c *tunnelClient) reportMCPTools(ctx context.Context, sessionID, resourceID uuid.UUID, batch []*gatewayv1.MCPTool) ([]MCPToolPin, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.ReportMCPTools(ctx, connect.NewRequest(&gatewayv1.ReportMCPToolsRequest{
		SessionId: sessionID.String(), ResourceId: resourceID.String(), Tools: batch,
	}))
	if err != nil {
		return nil, err
	}
	out := make([]MCPToolPin, len(resp.Msg.GetPins()))
	for i, p := range resp.Msg.GetPins() {
		if len(p.GetHash()) != 32 {
			return nil, errors.New("report mcp tools: invalid hash in response")
		}
		out[i] = MCPToolPin{Tool: p.GetTool(), Hash: [32]byte(p.GetHash()), Status: p.GetStatus()}
	}
	return out, nil
}

// reportBatches are the reportable tools in batches of at most
// maxReportTools tools and maxReportBytes bytes. Every copy of a name listed
// twice is left out: the server refuses a report naming a tool twice.
func reportBatches(tools []MCPTool) [][]*gatewayv1.MCPTool {
	names := make(map[string]int, len(tools))
	for _, t := range tools {
		names[t.Name]++
	}
	var out [][]*gatewayv1.MCPTool
	var cur []*gatewayv1.MCPTool
	size := 0
	for _, t := range tools {
		if names[t.Name] > 1 || !reportable(t) {
			continue
		}
		m := &gatewayv1.MCPTool{Name: t.Name, Hash: t.Hash[:], Description: t.Description,
			InputSchemaJson: string(t.InputSchema), ReadOnlyHint: t.ReadOnlyHint}
		n := proto.Size(m)
		if len(cur) == maxReportTools || len(cur) > 0 && size+n > maxReportBytes {
			out, cur, size = append(out, cur), nil, 0
		}
		cur, size = append(cur, m), size+n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// reportable reports whether the server accepts t: a valid name, UTF-8 text
// within the bounds without NUL (Postgres text and jsonb refuse it) and an
// input schema that is a JSON object.
func reportable(t MCPTool) bool {
	var schema map[string]json.RawMessage
	return mcp.ValidToolName(t.Name) && len(t.Description) <= maxToolText && len(t.InputSchema) <= maxToolText &&
		utf8.ValidString(t.Description) && utf8.Valid(t.InputSchema) &&
		!strings.Contains(t.Description, "\x00") && !bytes.Contains(t.InputSchema, []byte(`\u0000`)) &&
		json.Unmarshal(t.InputSchema, &schema) == nil && schema != nil
}

// RefreshCredential gets a new upstream credential of the open mcp session
// sessionID (a token or an assertion); an answer without one is an error.
func (c *tunnelClient) RefreshCredential(ctx context.Context, sessionID uuid.UUID) (Secret, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RefreshCredential(ctx, connect.NewRequest(&gatewayv1.RefreshCredentialRequest{
		SessionId: sessionID.String(),
	}))
	if err != nil {
		return Secret{}, err
	}
	cred := resp.Msg.GetCredential()
	if len(cred.GetValue()) == 0 {
		return Secret{}, errors.New("refresh credential: no credential in response")
	}
	return Secret{Kind: cred.GetKind(), Value: cred.GetValue()}, nil
}
