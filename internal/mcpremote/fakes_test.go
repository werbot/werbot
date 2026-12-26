package mcpremote

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/relay"
)

const (
	publicURL = "https://werbot.test"
	webURL    = "https://ui.werbot.test"
	rawGood   = "opaque-good"
)

var errBadToken = errors.New("bad token")

// fakeVerifier answers rawGood with its token and every other one with
// errBadToken; tokens maps further raw tokens.
type fakeVerifier struct {
	mu     sync.Mutex
	tokens map[string]Token
	calls  int
}

func validToken() Token {
	return Token{OrgID: uuid.New(), UserID: uuid.New(), CLISessionID: uuid.New(), AgentID: uuid.New(),
		Audience: Resource(publicURL), ClientKind: clientKindCIMD, Scopes: []string{"mcp", "offline_access"},
		Expiry: time.Now().Add(10 * time.Minute)}
}

func (v *fakeVerifier) VerifyAccessToken(_ context.Context, raw string) (Token, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	if t, ok := v.tokens[raw]; ok {
		return t, nil
	}
	return Token{}, errBadToken
}

func (v *fakeVerifier) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// fakeRuns answers RunForSession with run or err and records the clients.
type fakeRuns struct {
	mu      sync.Mutex
	run     RunInfo
	err     error
	clients []string
}

func (r *fakeRuns) RunForSession(_ context.Context, _, _ uuid.UUID, client string) (RunInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients = append(r.clients, client)
	return r.run, r.err
}

func (r *fakeRuns) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.clients)
}

// dialCall is one Dialer call: its principal, resource, command and tool call.
type dialCall struct {
	p                 principal.Principal
	resource, command string
	toolCall          *uuid.UUID
	ctx               context.Context
}

// fakeDialer answers Exec with pipe() and Stream with one end of a
// net.Pipe (closed with refuse at once when set), and records every call;
// called gets the first calls.
type fakeDialer struct {
	pipe   func() *testPipe
	refuse string
	mu     sync.Mutex
	calls  []dialCall
	called chan dialCall
}

func newFakeDialer(pipe func() *testPipe) *fakeDialer {
	return &fakeDialer{pipe: pipe, called: make(chan dialCall, 16)}
}

func (d *fakeDialer) record(c dialCall) {
	d.mu.Lock()
	d.calls = append(d.calls, c)
	d.mu.Unlock()
	select {
	case d.called <- c:
	default:
	}
}

func (d *fakeDialer) Exec(ctx context.Context, p principal.Principal, resource, command string, toolCallID *uuid.UUID) (relay.Pipe, error) {
	d.record(dialCall{p: p, resource: resource, command: command, toolCall: toolCallID, ctx: ctx})
	return d.pipe(), nil
}

func (d *fakeDialer) Stream(ctx context.Context, p principal.Principal, resource, target string) (net.Conn, error) {
	d.record(dialCall{p: p, resource: resource, command: target, ctx: ctx})
	c, _ := net.Pipe()
	if d.refuse != "" {
		return closedConn{c, d.refuse}, nil
	}
	return c, nil
}

// closedConn is a relay stream the gateway closed with reason: writes go
// nowhere, reads end with its CloseError.
type closedConn struct {
	net.Conn
	reason string
}

func (c closedConn) Write(b []byte) (int, error) { return len(b), nil }
func (c closedConn) Read([]byte) (int, error)    { return 0, relay.CloseError{Reason: c.reason} }

func (d *fakeDialer) seen() []dialCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// testPipe plays data in chunks, then ends with end (held open until Close
// when end is ""); it records its closes.
type testPipe struct {
	data   chan []byte
	end    string
	closed chan struct{}
	once   sync.Once
	mu     sync.Mutex
	closes []string
}

// execPipe is a pipe of the exec frames fs, in chunks of 7 bytes.
func execPipe(end string, fs ...*gatewayv1.ExecFrame) *testPipe {
	const size = 7
	var buf bytes.Buffer
	for _, f := range fs {
		if _, err := protodelim.MarshalTo(&buf, f); err != nil {
			panic(err)
		}
	}
	b := buf.Bytes()
	p := &testPipe{data: make(chan []byte, len(b)/size+1), end: end, closed: make(chan struct{})}
	for ; len(b) > 0; b = b[min(size, len(b)):] {
		p.data <- b[:min(size, len(b))]
	}
	if end != "" {
		close(p.data)
	}
	return p
}

func stdout(s string) *gatewayv1.ExecFrame {
	return &gatewayv1.ExecFrame{Frame: &gatewayv1.ExecFrame_Stdout{Stdout: []byte(s)}}
}

func stderr(s string) *gatewayv1.ExecFrame {
	return &gatewayv1.ExecFrame{Frame: &gatewayv1.ExecFrame_Stderr{Stderr: []byte(s)}}
}

func exitCode(c int32) *gatewayv1.ExecFrame {
	return &gatewayv1.ExecFrame{Frame: &gatewayv1.ExecFrame_ExitCode{ExitCode: c}}
}

func (p *testPipe) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	select {
	case d, ok := <-p.data:
		if ok {
			return d, 0, 0, nil, nil
		}
		return nil, 0, 0, nil, relay.CloseError{Reason: p.end}
	case <-p.closed:
		return nil, 0, 0, nil, relay.CloseError{Reason: relay.ReasonClosed}
	}
}

func (p *testPipe) Write([]byte) error                        { return nil }
func (p *testPipe) Resize(_, _ int) error                     { return nil }
func (p *testPipe) Command(*gatewayv1.ModeratorCommand) error { return nil }
func (p *testPipe) OnTaken(func(uint32))                      {}

func (p *testPipe) Close(reason string) error {
	p.mu.Lock()
	p.closes = append(p.closes, reason)
	p.mu.Unlock()
	p.once.Do(func() { close(p.closed) })
	return nil
}

func (p *testPipe) closeReasons() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.closes)
}

// fakeAPI is the in-process server API: two resources, recorded tool
// calls with a fixed id, the principal of the last GetRun and of each
// ListProxyTools, which answers no tools.
type fakeAPI struct {
	callID  uuid.UUID
	mu      sync.Mutex
	getRun  []principal.Principal
	proxies []principal.Principal
}

func (a *fakeAPI) ListAccessibleResources(context.Context, *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	return connect.NewResponse(&werbotv1.ListAccessibleResourcesResponse{Resources: []*werbotv1.AccessibleResource{
		{Id: uuid.NewString(), Name: "web1", Type: "ssh", Allowed: true},
		{Id: uuid.NewString(), Name: "pg1", Type: "postgres", Allowed: true}}}), nil
}

func (a *fakeAPI) CreateRequest(context.Context, *connect.Request[werbotv1.CreateRequestRequest]) (*connect.Response[werbotv1.CreateRequestResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, nil)
}

func (a *fakeAPI) ListRequests(context.Context, *connect.Request[werbotv1.ListRequestsRequest]) (*connect.Response[werbotv1.ListRequestsResponse], error) {
	return connect.NewResponse(&werbotv1.ListRequestsResponse{}), nil
}

func (a *fakeAPI) RecordToolCall(context.Context, *connect.Request[werbotv1.RecordToolCallRequest]) (*connect.Response[werbotv1.RecordToolCallResponse], error) {
	return connect.NewResponse(&werbotv1.RecordToolCallResponse{Id: a.callID.String()}), nil
}

func (a *fakeAPI) FinishToolCall(context.Context, *connect.Request[werbotv1.FinishToolCallRequest]) (*connect.Response[werbotv1.FinishToolCallResponse], error) {
	return connect.NewResponse(&werbotv1.FinishToolCallResponse{}), nil
}

func (a *fakeAPI) GetRun(ctx context.Context, req *connect.Request[werbotv1.GetRunRequest]) (*connect.Response[werbotv1.GetRunResponse], error) {
	p, _ := principal.From(ctx)
	a.mu.Lock()
	a.getRun = append(a.getRun, p)
	a.mu.Unlock()
	return connect.NewResponse(&werbotv1.GetRunResponse{Run: &werbotv1.AgentRun{Id: req.Msg.GetId(), Status: "running",
		MaxActions: 100, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}}), nil
}

func (a *fakeAPI) ProposePlan(context.Context, *connect.Request[werbotv1.ProposePlanRequest]) (*connect.Response[werbotv1.ProposePlanResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, nil)
}

func (a *fakeAPI) ListProxyTools(ctx context.Context, _ *connect.Request[werbotv1.ListProxyToolsRequest]) (*connect.Response[werbotv1.ListProxyToolsResponse], error) {
	p, _ := principal.From(ctx)
	a.mu.Lock()
	a.proxies = append(a.proxies, p)
	a.mu.Unlock()
	return connect.NewResponse(&werbotv1.ListProxyToolsResponse{}), nil
}

func (a *fakeAPI) principals() []principal.Principal {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.getRun)
}
