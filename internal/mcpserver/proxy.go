package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/version"
)

// ProxyToolsTTL is how long a run lists its proxy tools from cache.
const ProxyToolsTTL = 60 * time.Second

// proxySep joins a resource and its tool in a proxy tool name; the server's
// own tools never contain it.
const proxySep = "__"

// proxyTarget is the upstream tool a proxy tool calls.
type proxyTarget struct{ resource, tool string }

// proxyList is the proxy tools of a run as tools/list shows them, and their
// targets by name.
type proxyList struct {
	tools   []*mcp.Tool
	targets map[string]proxyTarget
}

// proxyTools is the receiving middleware of the proxy tools: tools/list adds
// them to the tools of next, tools/call of a proxy name calls its upstream
// tool (callProxy); anything else passes to next.
func (s *server) proxyTools(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch r := req.(type) {
		case *mcp.ListToolsRequest:
			res, err := next(ctx, method, req)
			return s.listProxy(ctx, r, res, err)
		case *mcp.CallToolRequest:
			if strings.Contains(r.Params.Name, proxySep) {
				return s.callProxy(ctx, r)
			}
		}
		return next(ctx, method, req)
	}
}

// listProxy appends the proxy tools of the run (BeforeCall starts or finds
// it) to the last page of the server's tools; without a run or a list it
// answers the server's tools alone.
func (s *server) listProxy(ctx context.Context, req *mcp.ListToolsRequest, res mcp.Result, err error) (mcp.Result, error) {
	lr, ok := res.(*mcp.ListToolsResult)
	if err != nil || !ok || lr.NextCursor != "" {
		return res, err
	}
	l, lerr := s.runProxies(ctx, req)
	if lerr != nil {
		s.log.Warn("mcp: list the proxy tools", "error", lerr)
		return res, nil
	}
	lr.Tools = slices.Concat(lr.Tools, l.tools)
	return lr, nil
}

// runProxies is the cached proxy list of the run that BeforeCall starts or finds.
func (s *server) runProxies(ctx context.Context, req RunRequest) (proxyList, error) {
	ctx, err := s.beforeCall(ctx, req)
	if err != nil {
		return proxyList{}, err
	}
	return s.proxy.get(ctx, false, s.fetchProxy)
}

// fetchProxy lists the proxy tools of the run of ctx: "<resource>__<tool>"
// with the pinned description and input schema, read-only when the only
// class is read.
func (s *server) fetchProxy(ctx context.Context) (proxyList, error) {
	res, err := s.api.Agents.ListProxyTools(ctx, connect.NewRequest(&werbotv1.ListProxyToolsRequest{}))
	if err != nil {
		return proxyList{}, err
	}
	l := proxyList{targets: map[string]proxyTarget{}}
	for _, t := range res.Msg.GetTools() {
		name := t.GetResource() + proxySep + t.GetName()
		ro := slices.Equal(t.GetClasses(), []string{"read"})
		l.tools = append(l.tools, &mcp.Tool{Name: name, Description: t.GetDescription(),
			InputSchema: json.RawMessage(t.GetInputSchemaJson()),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: ro, DestructiveHint: new(!ro)}})
		l.targets[name] = proxyTarget{resource: t.GetResource(), tool: t.GetName()}
	}
	return l, nil
}

// target is the upstream tool of name, the list asked again on a miss.
func (s *server) target(ctx context.Context, name string) (proxyTarget, bool, error) {
	for _, fresh := range []bool{false, true} {
		l, err := s.proxy.get(ctx, fresh, s.fetchProxy)
		if err != nil {
			return proxyTarget{}, false, err
		}
		if t, ok := l.targets[name]; ok {
			return t, true, nil
		}
	}
	return proxyTarget{}, false, nil
}

// callProxy runs a proxy tool as addTool runs the server's own: BeforeCall,
// the recorded call with masked arguments, the upstream tool through the
// warm session of the run, its result as it is, the finished call. A
// JSON-RPC error of the upstream is answered as it is; any other failure is
// a tool error.
func (s *server) callProxy(ctx context.Context, req *mcp.CallToolRequest) (mcp.Result, error) {
	start := time.Now()
	ctx, err := s.beforeCall(ctx, req)
	if err != nil {
		return toolError(err), nil
	}
	t, ok, err := s.target(ctx, req.Params.Name)
	if err == nil && !ok {
		err = fmt.Errorf("werbot: tool %s is not available", req.Params.Name)
	}
	if err != nil {
		return toolError(err), nil
	}
	id, err := s.record(ctx, req.Params)
	if err != nil {
		return toolError(err), nil
	}
	ctx = WithToolCall(ctx, id)
	res, inTool, err := s.callUpstream(ctx, t, req.Params.Arguments)
	s.finish(ctx, id, proxyStatus(res, err))
	if s.opts.Overhead != nil {
		s.opts.Overhead.Observe((time.Since(start) - inTool).Seconds())
	}
	if _, rpc := errors.AsType[*jsonrpc.Error](err); rpc {
		return nil, err
	}
	if err != nil {
		return toolError(err), nil
	}
	return res, nil
}

// callUpstream calls t with args on the warm session of the run of ctx; a
// failure that is not a JSON-RPC error and not the end of ctx closes the
// session.
func (s *server) callUpstream(ctx context.Context, t proxyTarget, args json.RawMessage) (*mcp.CallToolResult, time.Duration, error) {
	run, err := mustRun(ctx)
	if err != nil {
		return nil, 0, err
	}
	cs, release, err := s.warm.Session(ctx, run, t.resource, s.openProxy(t.resource))
	if err != nil {
		return nil, 0, openError(err)
	}
	p := &mcp.CallToolParams{Name: t.tool}
	if len(args) > 0 {
		p.Arguments = args
	}
	start := time.Now()
	res, err := cs.CallTool(ctx, p)
	inTool := time.Since(start)
	_, rpc := errors.AsType[*jsonrpc.Error](err)
	release(err != nil && !rpc && ctx.Err() == nil)
	return res, inTool, err
}

// openError is the cause of a tool error for a session that did not open:
// the gateway's refusal text, else the error without its chain, so a
// JSON-RPC error of the failed initialize never passes as the upstream's
// answer to the call.
func openError(err error) error {
	if r, ok := errors.AsType[Refusal](err); ok {
		return r
	}
	return fmt.Errorf("werbot: upstream session: %v", err) //nolint:errorlint // the chain is dropped on purpose
}

// openProxy opens an MCP client session to resource over one gateway stream
// at a time (Backend.Dial); the stream closes with the session.
func (s *server) openProxy(resource string) func(context.Context) (*mcp.ClientSession, error) {
	return func(ctx context.Context) (*mcp.ClientSession, error) {
		tr := &http.Transport{MaxConnsPerHost: 1, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.b.Dial(ctx, resource)
		}}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "werbot", Version: version.Version}, nil).Connect(sdkless{ctx},
			&mcp.StreamableClientTransport{Endpoint: "http://" + resource + "/mcp", HTTPClient: &http.Client{Transport: tr},
				DisableStandaloneSSE: true, MaxRetries: -1}, nil)
		if err != nil {
			tr.CloseIdleConnections()
			return nil, err
		}
		go func() { _ = cs.Wait(); tr.CloseIdleConnections() }()
		return cs, nil
	}
}

// sdkless hides the go-sdk's own values of a call's ctx from the upstream
// session it opens: on remote /mcp the request ctx carries the protocol
// version the agent negotiated, and the go-sdk client would send it as the
// Mcp-Protocol-Version of its initialize, which a stateful upstream refuses.
type sdkless struct{ context.Context }

var sdkPkg = reflect.TypeFor[mcp.Implementation]().PkgPath()

func (c sdkless) Value(key any) any {
	if t := reflect.TypeOf(key); t != nil && t.PkgPath() == sdkPkg {
		return nil
	}
	return c.Context.Value(key)
}

// proxyStatus is the FinishToolCall status of an upstream answer: a session
// the gateway refused by policy and its approval and denial texts are
// denied (as db_query), any other error is error, else ok.
func proxyStatus(res *mcp.CallToolResult, err error) string {
	if err != nil {
		if r, ok := errors.AsType[Refusal](err); ok && gatewayRefusals[string(r)] == "denied" {
			return "denied"
		}
		return "error"
	}
	if !res.IsError {
		return "ok"
	}
	switch txt := firstText(res); {
	case strings.HasPrefix(txt, "werbot: approval required"):
		return "pending_approval"
	case strings.HasPrefix(txt, "werbot: tool call denied"):
		return "denied"
	}
	return "error"
}

func firstText(res *mcp.CallToolResult) string {
	if len(res.Content) == 0 {
		return ""
	}
	if t, ok := res.Content[0].(*mcp.TextContent); ok {
		return t.Text
	}
	return ""
}

// toolError is the tool error of err.
func toolError(err error) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	res.SetError(err)
	return res
}
