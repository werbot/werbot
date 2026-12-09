package tunnel

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// callsFake answers a module call with "pong:" and the payload, or err, and
// records the callers.
type callsFake struct {
	mu    sync.Mutex
	calls []Gateway
	err   error
}

func (c *callsFake) Call(_ context.Context, gw Gateway, method string, req []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, gw)
	if c.err != nil {
		return nil, c.err
	}
	return append([]byte("pong:"+method+":"), req...), nil
}

func (c *callsFake) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func moduleCall(g *gw, method string, payload []byte) ([]byte, error) {
	res, err := g.client.ModuleCall(ctx, connect.NewRequest(&gatewayv1.ModuleCallRequest{Method: method, Payload: payload}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPayload(), nil
}

// TestModuleCallRoutes: a call reaches ModuleCalls with the instance of the
// client certificate and its answer comes back; a revoked instance is
// refused before ModuleCalls; a module error keeps its code; an invalid
// method or a payload over 1 MiB is refused by the request rules; without
// ModuleCalls every call is unknown.
func TestModuleCallRoutes(t *testing.T) {
	calls := &callsFake{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.ModuleCalls = calls })
	g := b.instance(t, b.org, uuid.New())

	out, err := moduleCall(g, "dyncreds.ping", []byte("x"))
	if err != nil || string(out) != "pong:dyncreds.ping:x" {
		t.Fatalf("answer %q, %v", out, err)
	}
	if calls.count() != 1 || !sameCaller(calls.calls[0], g.Gateway) {
		t.Fatalf("callers %+v, want %+v", calls.calls, g.Gateway)
	}
	if _, err := moduleCall(g, "dyncreds.ping", bytes.Repeat([]byte{1}, 1<<20)); err != nil {
		t.Fatalf("1 MiB payload: %v", err)
	}

	for name, req := range map[string]struct {
		method  string
		payload []byte
	}{
		"no module":   {"ping", nil},
		"upper case":  {"dyncreds.Ping", nil},
		"long name":   {"dyncreds." + strings.Repeat("a", 65), nil},
		"big payload": {"dyncreds.ping", bytes.Repeat([]byte{1}, 1<<20+1)},
	} {
		_, err := moduleCall(g, req.method, req.payload)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s: err = %v, want invalid_argument", name, err)
		}
	}
	calls.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("x"))
	_, err = moduleCall(g, "dyncreds.ping", nil)
	wantCode(t, err, connect.CodeFailedPrecondition, "x")
	if calls.count() != 3 {
		t.Fatalf("calls = %d, want 3: refused requests never reach ModuleCalls", calls.count())
	}

	b.f.with(func(f *fake) { f.authErr[g.InstanceID] = apperr.ErrUnauthenticated })
	b.hub.OrgChanged(b.org.String())
	_, err = moduleCall(g, "dyncreds.ping", nil)
	wantCode(t, err, connect.CodeUnauthenticated, "")
	if calls.count() != 3 {
		t.Fatal("a revoked instance reached ModuleCalls")
	}

	plain := newBench(t, nil).instance(t, uuid.New(), uuid.New())
	_, err = moduleCall(plain, "dyncreds.ping", nil)
	wantCode(t, err, connect.CodeUnimplemented, "unknown module call dyncreds.ping")
}
