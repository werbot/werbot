package mcpserver

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// Run serves MCP on in/out until in reaches EOF or ctx ends, then closes the
// warm sessions and the kept connections and ends the run if one started. A failed exchange is a
// tool error, never an exit.
func Run(ctx context.Context, in io.Reader, out io.Writer, opts Options) error {
	if opts.Dial == nil {
		opts.Dial = connectcli.Dial
	}
	b := newSSHBackend(opts)
	warm := NewWarmPool(b.Dial, WarmIdle)
	s := newServer(b, ServerOptions{BeforeCall: b.ensureRun, Warm: warm, pendingAfter: opts.pendingAfter}, b.cache)
	err := s.mcp.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}})
	_ = warm.Close() // a session that fails to close ends with its SSH connection
	b.conns.close()
	b.end(ctx)
	return err
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// sshBackend is the stdio transport: one agent run of the profile, its
// certificate for the gateway and its token for the API.
type sshBackend struct {
	opts  Options
	api   AgentAPI
	cache *resourceCache
	conns *sshConns // of Exec

	mu  sync.Mutex // one exchange at a time
	run atomic.Pointer[clientauth.AgentProfile]
}

func newSSHBackend(opts Options) *sshBackend {
	b := &sshBackend{opts: opts, cache: newResourceCache(), conns: newSSHConns()}
	hc, server := &http.Client{Transport: runTransport{b}}, opts.Profile.Server
	b.api = AgentAPI{
		Resources: werbotv1connect.NewResourceServiceClient(hc, server),
		Requests:  werbotv1connect.NewAccessRequestServiceClient(hc, server),
		Agents:    werbotv1connect.NewAgentServiceClient(hc, server),
	}
	return b
}

func (b *sshBackend) API() AgentAPI { return b.api }

// ensureRun is BeforeCall: it starts the run on the first call or list, the
// client name from the request; a failed exchange is tried again next time.
func (b *sshBackend) ensureRun(ctx context.Context, req RunRequest) (context.Context, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if run := b.run.Load(); run != nil {
		return WithRun(ctx, run.RunID), nil
	}
	client := ClientName(req)
	run, err := b.opts.Profile.ExchangeAgent(ctx, b.agentName(client), client, b.opts.Reason)
	if err != nil {
		return nil, err
	}
	b.run.Store(run)
	return WithRun(ctx, run.RunID), nil
}

// agentName is the agent of the run: an agent profile's own (ExchangeAgent
// refuses another flag), else the flag or the client name.
func (b *sshBackend) agentName(client string) string {
	return AgentName(cmp.Or(b.opts.Agent, b.opts.Profile.Agent), client)
}

// current is the started run.
func (b *sshBackend) current() (*clientauth.AgentProfile, error) {
	if run := b.run.Load(); run != nil {
		return run, nil
	}
	return nil, errNoRun
}

// end finishes the run (client_exit) even after ctx ended.
func (b *sshBackend) end(ctx context.Context) {
	run := b.run.Load()
	if run == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	if err := run.End(ctx); err != nil {
		slog.Warn("mcp: end the agent run", "run_id", run.RunID, "error", err)
	}
}

// runTransport sends each API call with the token of the current run.
type runTransport struct{ b *sshBackend }

func (t runTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	run, err := t.b.current()
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	return run.HTTPClient().Transport.RoundTrip(r)
}
