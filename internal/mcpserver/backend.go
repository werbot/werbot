package mcpserver

import (
	"context"
	"io"
	"net"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// Backend is the transport of the tools: how a call reaches the gateway and
// the server API. stdio is sshBackend (the agent run certificate); the
// remote endpoint brings its own.
type Backend interface {
	// Dial opens a gateway stream to resource (db_query); ctx bounds only
	// the setup: the stream lives until Close.
	Dial(ctx context.Context, resource string) (net.Conn, error)
	// Exec starts command on resource without a terminal, as the tool call
	// ToolCallFrom(ctx); ctx bounds only the setup.
	Exec(ctx context.Context, resource, command string) (ExecResult, error)
	API() AgentAPI
}

// ExecResult is one running command: read Stdout and Stderr to EOF, then
// Wait reports the exit code; an end without one is an error. Close is
// idempotent, stops the command and ends Stdout and Stderr, so their
// readers return.
type ExecResult struct {
	Stdout, Stderr io.Reader
	Wait           func() (exitCode int, err error)
	Close          func() error
	// NotReady tells the backend that the gateway refused the command because
	// it takes no new sessions (it drains, it is busy) and reports whether
	// another Exec may run the command: it cannot have started and may meet
	// another gateway. nil: no.
	NotReady func(ctx context.Context) bool
}

// AgentAPI is the part of the server API the tools call. stdio passes the
// Connect clients of the run token; the remote endpoint passes in-process
// adapters that validate each request first.
type AgentAPI struct {
	Resources ResourceLister
	Requests  RequestClient
	Agents    AgentClient
}

// ResourceLister lists the resources of the run.
type ResourceLister interface {
	ListAccessibleResources(context.Context, *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error)
}

// RequestClient creates and lists the access requests of the run.
type RequestClient interface {
	CreateRequest(context.Context, *connect.Request[werbotv1.CreateRequestRequest]) (*connect.Response[werbotv1.CreateRequestResponse], error)
	ListRequests(context.Context, *connect.Request[werbotv1.ListRequestsRequest]) (*connect.Response[werbotv1.ListRequestsResponse], error)
}

// AgentClient records the tool calls of the run, reads the run, proposes its
// plans and lists its proxy tools.
type AgentClient interface {
	RecordToolCall(context.Context, *connect.Request[werbotv1.RecordToolCallRequest]) (*connect.Response[werbotv1.RecordToolCallResponse], error)
	FinishToolCall(context.Context, *connect.Request[werbotv1.FinishToolCallRequest]) (*connect.Response[werbotv1.FinishToolCallResponse], error)
	GetRun(context.Context, *connect.Request[werbotv1.GetRunRequest]) (*connect.Response[werbotv1.GetRunResponse], error)
	ProposePlan(context.Context, *connect.Request[werbotv1.ProposePlanRequest]) (*connect.Response[werbotv1.ProposePlanResponse], error)
	ListProxyTools(context.Context, *connect.Request[werbotv1.ListProxyToolsRequest]) (*connect.Response[werbotv1.ListProxyToolsResponse], error)
}

type (
	runKey      struct{}
	toolCallKey struct{}
)

// WithRun is ctx for the agent run runID; BeforeCall returns it.
func WithRun(ctx context.Context, runID uuid.UUID) context.Context {
	return context.WithValue(ctx, runKey{}, runID)
}

// RunFrom is the agent run of ctx.
func RunFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(runKey{}).(uuid.UUID)
	return id, ok
}

// WithToolCall is ctx for the recorded tool call id.
func WithToolCall(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, toolCallKey{}, id)
}

// ToolCallFrom is the recorded tool call of ctx.
func ToolCallFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(toolCallKey{}).(uuid.UUID)
	return id, ok
}
