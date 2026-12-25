package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/structpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/internal/platform/argmask"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/version"
)

// ServerOptions configure NewServer.
type ServerOptions struct {
	// BeforeCall runs first on every tools/call and tools/list; the ctx it
	// returns carries WithRun. On a call an error is the tool error and runs
	// nothing else; a list without a run lists no proxy tools.
	BeforeCall func(ctx context.Context, req RunRequest) (context.Context, error)
	Warm       *WarmPool          // nil: NewWarmPool(b.Dial, WarmIdle)
	Overhead   *metrics.Histogram // nil: not measured; else the seconds a call spends outside its tool
	Logger     *slog.Logger       // nil: slog.Default()

	pendingAfter time.Duration // 0: dbquery.PendingAfter; tests shrink it
}

// maxTraceparent is the longest traceparent RecordToolCall accepts.
const maxTraceparent = 55

// endTimeout bounds the calls that report an outcome after the client left.
const endTimeout = 10 * time.Second

var errNoRun = errors.New("agent run is not started")

// RunRequest is a request that runs BeforeCall: a tools/call or a tools/list.
type RunRequest interface {
	ClientInfo() *mcp.Implementation
}

// server holds the tools of one transport. Per-call state lives in ctx
// (WithRun, WithToolCall) and in the per-run caches.
type server struct {
	mcp          *mcp.Server
	b            Backend
	api          AgentAPI
	opts         ServerOptions
	log          *slog.Logger
	warm         *WarmPool
	cache        *resourceCache
	proxy        *runCache[proxyList]
	pendingAfter time.Duration
}

// NewServer is the MCP server of the tools over b.
func NewServer(b Backend, opts ServerOptions) *mcp.Server {
	return newServer(b, opts, newResourceCache()).mcp
}

// newServer shares cache with b (stdio resolves resources through it too).
func newServer(b Backend, opts ServerOptions, cache *resourceCache) *server {
	s := &server{mcp: mcp.NewServer(&mcp.Implementation{Name: "werbot", Version: version.Version}, nil),
		b: b, api: b.API(), opts: opts, log: opts.Logger, warm: opts.Warm, cache: cache, pendingAfter: opts.pendingAfter,
		proxy: newRunCache[proxyList](ProxyToolsTTL)}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.warm == nil {
		s.warm = NewWarmPool(b.Dial, WarmIdle)
	}
	if s.pendingAfter == 0 {
		s.pendingAfter = dbquery.PendingAfter
	}
	s.addTools()
	s.addPlanTool()
	s.mcp.AddReceivingMiddleware(s.proxyTools)
	return s
}

// ClientName is the client of req: its clientInfo (initialize, else _meta)
// name, else "unknown".
func ClientName(req RunRequest) string {
	if ci := req.ClientInfo(); ci != nil && ci.Name != "" {
		return ci.Name
	}
	return "unknown"
}

// mustRun is the agent run of ctx, else errNoRun.
func mustRun(ctx context.Context) (uuid.UUID, error) {
	if id, ok := RunFrom(ctx); ok {
		return id, nil
	}
	return uuid.Nil, errNoRun
}

// toolFunc does the work of a tool; status is what FinishToolCall records.
type toolFunc[In, Out any] func(ctx context.Context, in In) (out Out, status string, err error)

// addTool registers h as t: BeforeCall, then the call is recorded with its
// masked arguments, h runs with WithToolCall and the call is finished with
// h's status. A refused BeforeCall or RecordToolCall is a tool error and
// runs nothing. Each of hide changes the decoded arguments of the record
// before their secret-named keys are masked.
func addTool[In, Out any](s *server, t *mcp.Tool, h toolFunc[In, Out], hide ...func(args map[string]any)) {
	mcp.AddTool(s.mcp, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		var out Out
		ctx, id, err := s.begin(ctx, req, hide...)
		if err != nil {
			return nil, out, err
		}
		body := time.Now()
		out, status, err := h(ctx, in)
		inTool := time.Since(body)
		if err != nil {
			status = "error"
		}
		s.finish(ctx, id, status)
		if s.opts.Overhead != nil {
			s.opts.Overhead.Observe((time.Since(start) - inTool).Seconds())
		}
		return nil, out, err
	})
}

// begin runs BeforeCall and records the call; ctx carries the call.
func (s *server) begin(ctx context.Context, req *mcp.CallToolRequest, hide ...func(map[string]any)) (context.Context, uuid.UUID, error) {
	ctx, err := s.beforeCall(ctx, req)
	if err != nil {
		return nil, uuid.Nil, err
	}
	id, err := s.record(ctx, req.Params, hide...)
	if err != nil {
		return nil, uuid.Nil, err
	}
	return WithToolCall(ctx, id), id, nil
}

// beforeCall runs BeforeCall when set.
func (s *server) beforeCall(ctx context.Context, req RunRequest) (context.Context, error) {
	if s.opts.BeforeCall == nil {
		return ctx, nil
	}
	return s.opts.BeforeCall(ctx, req)
}

// record reports the call with its arguments changed by hide, then masked by
// key, and the traceparent from _meta.
func (s *server) record(ctx context.Context, p *mcp.CallToolParamsRaw, hide ...func(map[string]any)) (uuid.UUID, error) {
	var args map[string]any
	_ = json.Unmarshal(p.Arguments, &args) // the SDK checked them against the input schema; a proxy tool's upstream checks them
	for _, f := range hide {
		f(args)
	}
	argmask.Keys(args)
	st, err := structpb.NewStruct(args)
	if err != nil {
		return uuid.Nil, err
	}
	tp, _ := p.Meta["traceparent"].(string)
	if len(tp) > maxTraceparent {
		tp = ""
	}
	res, err := s.api.Agents.RecordToolCall(ctx, connect.NewRequest(&werbotv1.RecordToolCallRequest{Tool: p.Name, Arguments: st, Traceparent: tp}))
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(res.Msg.GetId())
}

// finish reports the outcome of call id, even when the client went away.
func (s *server) finish(ctx context.Context, id uuid.UUID, status string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	if _, err := s.api.Agents.FinishToolCall(ctx, connect.NewRequest(&werbotv1.FinishToolCallRequest{Id: id.String(), Status: status})); err != nil {
		s.log.Warn("mcp: finish a tool call", "tool_call_id", id, "error", err)
	}
}
