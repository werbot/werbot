package mcpserver

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// execCall is one Backend.Exec the fake saw.
type execCall struct {
	resource, command string
	toolCall          uuid.UUID
	run               uuid.UUID
}

// fakeBackend records its calls; exec answers Exec, Dial opens a fake
// PostgreSQL on net.Pipe. The API is the fake API's handlers.
type fakeBackend struct {
	api  AgentAPI
	exec func() ExecResult

	mu    sync.Mutex
	execs []execCall
	dials []string
}

func newFakeBackend(a *fakeAPI, exec func() ExecResult) *fakeBackend {
	return &fakeBackend{api: AgentAPI{Resources: a, Requests: a, Agents: a}, exec: exec}
}

func (b *fakeBackend) API() AgentAPI { return b.api }

func (b *fakeBackend) Exec(ctx context.Context, resource, command string) (ExecResult, error) {
	call, _ := ToolCallFrom(ctx)
	run, _ := RunFrom(ctx)
	b.mu.Lock()
	b.execs = append(b.execs, execCall{resource, command, call, run})
	b.mu.Unlock()
	return b.exec(), nil
}

func (b *fakeBackend) Dial(_ context.Context, resource string) (net.Conn, error) {
	b.mu.Lock()
	b.dials = append(b.dials, resource)
	b.mu.Unlock()
	local, remote := net.Pipe()
	go func() { serveFakeDB(remote); _ = remote.Close() }()
	return local, nil
}

func (b *fakeBackend) seen() ([]execCall, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.execs), slices.Clone(b.dials)
}

// connectServer serves NewServer(b, opts) to a go-sdk client over in-memory
// transports.
func connectServer(t *testing.T, b Backend, opts ServerOptions) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := NewServer(b, opts).Connect(t.Context(), st, nil)
	require.NoError(t, err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	return cs
}

// withRun is a BeforeCall that puts run into ctx.
func withRun(run uuid.UUID) func(context.Context, *mcp.CallToolRequest) (context.Context, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest) (context.Context, error) {
		return WithRun(ctx, run), nil
	}
}

// doneExec is a command that wrote stdout and stderr and exited with code.
func doneExec(stdout, stderr string, code int) ExecResult {
	return ExecResult{Stdout: strings.NewReader(stdout), Stderr: strings.NewReader(stderr),
		Wait: func() (int, error) { return code, nil }, Close: func() error { return nil }}
}

// liveExec is a running command the test writes to; Close ends both streams
// and Wait then reports no exit status.
type liveExec struct {
	outW, errW *io.PipeWriter
	res        ExecResult
	closes     atomic.Int32
	code       atomic.Int64
	exited     atomic.Bool
}

func newLiveExec() *liveExec {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	e := &liveExec{outW: outW, errW: errW}
	e.res = ExecResult{Stdout: outR, Stderr: errR,
		Wait: func() (int, error) {
			if !e.exited.Load() {
				return 0, errors.New("closed without an exit status")
			}
			return int(e.code.Load()), nil
		},
		Close: func() error {
			e.closes.Add(1)
			_ = outR.Close()
			_ = errR.Close()
			return nil
		}}
	return e
}

// exit ends the command with code.
func (e *liveExec) exit(code int) {
	e.code.Store(int64(code))
	e.exited.Store(true)
	_ = e.outW.Close()
	_ = e.errW.Close()
}
