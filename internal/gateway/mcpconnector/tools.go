package mcpconnector

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/cedar-policy/cedar-go"

	connmcp "github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/gateway"
)

// callAction is the Cedar action of a tool call.
const callAction = "mcp.call"

// pinApproved is the status of a pin whose tool may be called.
const pinApproved = "approved"

// maxListPages bounds the pages of the gateway's own tools/list.
const maxListPages = 10

// maxCatalog bounds the catalog of a session.
const maxCatalog = 10000

// tool is what the catalog knows of an upstream tool from its last
// tools/list: its pin hash, its classes on this resource and the pin status
// the server last reported for that hash ("" when none).
type tool struct {
	hash     [32]byte
	classes  []string
	reported string
}

// learn puts the tools of one tools/list page into the catalog and reports
// those whose hash no snapshot pin holds. A tool read ambiguously, whose
// hash cannot be computed or whose name the page lists twice leaves the
// catalog: it is hidden and never called.
// ponytail: the catalog keeps every name it saw; past maxCatalog it starts
// over (a known tool then costs one more own tools/list). Rebuild it from
// complete listings if rotating names make that churn.
func (c *session) learn(ctx context.Context, page []listedTool) {
	if len(c.tools)+len(page) > maxCatalog {
		clear(c.tools)
	}
	names := make(map[string]int, len(page))
	for _, lt := range page {
		names[lt.Name]++
	}
	var report []gateway.MCPTool
	for _, lt := range page {
		t, readOnly, err := c.entry(lt)
		if err != nil || !lt.exact || names[lt.Name] > 1 {
			delete(c.tools, lt.Name)
			continue
		}
		c.tools[lt.Name] = t
		if pin, ok := c.pin(lt.Name); !ok || pin.Hash != t.hash {
			report = append(report, gateway.MCPTool{Name: lt.Name, Hash: t.hash, Description: lt.Description,
				InputSchema: lt.InputSchema, ReadOnlyHint: readOnly})
		}
	}
	c.report(ctx, report)
}

// entry is the catalog entry of lt: annotations count in its hash only when
// the resource trusts them.
func (c *session) entry(lt listedTool) (tool, bool, error) {
	var trusted json.RawMessage
	if c.cfg.GetTrustAnnotations() {
		trusted = lt.Annotations
	}
	h, err := ToolHash(lt.Description, lt.InputSchema, trusted)
	return tool{hash: h, classes: connmcp.Classes(c.cfg, lt.Name, lt.ReadOnly)}, lt.ReadOnly, err
}

// report reports tools and keeps the status the server answers for each
// hash. A failed report keeps none: the new tools stay hidden.
func (c *session) report(ctx context.Context, tools []gateway.MCPTool) {
	if len(tools) == 0 || c.h.ReportMCPTools == nil {
		return
	}
	pins, err := c.h.ReportMCPTools(ctx, tools)
	if err != nil {
		return
	}
	for _, p := range pins {
		if t, ok := c.tools[p.Tool]; ok && t.hash == p.Hash {
			t.reported = p.Status
			c.tools[p.Tool] = t
		}
	}
}

// pin is the snapshot pin of tool.
func (c *session) pin(name string) (gateway.MCPToolPin, bool) {
	if c.h.MCPToolPin == nil {
		return gateway.MCPToolPin{}, false
	}
	return c.h.MCPToolPin(name)
}

// available is the catalog entry of tool and whether it may be called: the
// snapshot pin approves its hash, or without a snapshot pin the last report
// did. A snapshot pin of another hash makes it unavailable at once.
func (c *session) available(name string) (tool, bool) {
	t, ok := c.tools[name]
	if !ok {
		return t, false
	}
	if pin, ok := c.pin(name); ok {
		return t, pin.Hash == t.hash && pin.Status == pinApproved
	}
	return t, t.reported == pinApproved
}

// visible reports whether tools/list shows tool: a valid name, available,
// and a call without arguments visible to the PDP (mcp.ToolVisible). The
// probe asks the PDP directly: it records no denial and requests no
// approval (Ruling G3); its request is the agent adapter's.
func (c *session) visible(name string) bool {
	t, ok := c.available(name)
	if !ok || !connmcp.ValidToolName(name) {
		return false
	}
	d := c.h.PDP.Decide(gateway.AccessRequest{Action: callAction, Kind: gateway.KindStream, Command: name,
		Tool: name, Args: cedar.Record{}, Classes: t.classes})
	return connmcp.ToolVisible(d.Allow, d.Obligations, d.Reasons)
}

// list forwards a tools/list request and answers it as the upstream did,
// without the tools the session may not see (an agent: the list answer
// alone, listBody). A 2xx answer that holds no list answer to the request
// the gateway can read is refused (502) and empties the catalog, so no tool
// of an unread list stays callable; any other status goes to the client as
// it is (relay).
func (c *session) list(w http.ResponseWriter, r *http.Request, body []byte, m *Message) {
	res, err := c.send(r, body)
	if err != nil {
		writeRPCError(w, http.StatusBadGateway, m.ID, errUnavailable)
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		_, _ = c.relay(w, r, res, m)
		return
	}
	raw, rerr := c.listBody(r, res, m.ID)
	if rerr == nil {
		raw, _, rerr = answer(res.Header.Get("Content-Type"), raw, m.ID, func(a listAnswer) []json.RawMessage { return c.filter(r.Context(), a) })
	}
	if rerr == nil {
		raw, rerr = c.filteredList(res.Header.Get("Content-Type"), raw, m)
	}
	if rerr != nil {
		clear(c.tools)
		writeRPCError(w, http.StatusBadGateway, m.ID, rerr)
		return
	}
	writeHeader(w, res)
	_, _ = w.Write(raw)
}

// filter learns the tools of list answer a and returns those the session
// may see.
func (c *session) filter(ctx context.Context, a listAnswer) []json.RawMessage {
	c.learn(ctx, a.tools)
	kept := make([]json.RawMessage, 0, len(a.raws))
	for i, raw := range a.raws {
		if c.visible(a.tools[i].Name) {
			kept = append(kept, raw)
		}
	}
	return kept
}
