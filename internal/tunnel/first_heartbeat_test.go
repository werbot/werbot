package tunnel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/version"
)

// CheckVersion accepts every version; versionFake has a policy.
func (f *fake) CheckVersion(context.Context, uuid.UUID, string) error { return nil }

func (f *fake) ForgetLost(context.Context, uuid.UUID, uuid.UUID, []uuid.UUID) error { return nil }

// versionFake is Gateways with a version policy, that of server 1.5.0, and Sessions
// that records ForgetLost.
type versionFake struct {
	Gateways
	Sessions
	hub *Hub

	mu         sync.Mutex
	override   string
	err        error // set: CheckVersion returns it
	orgs       []uuid.UUID
	registered []bool // per Heartbeat: whether the hub held a stream then
	forgot     []endCall
}

func (v *versionFake) ForgetLost(_ context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) error {
	v.set(func(v *versionFake) {
		v.forgot = append(v.forgot, endCall{orgID: orgID, instanceID: instanceID, active: active})
	})
	return apperr.ErrUnavailable // only logged
}

func (v *versionFake) CheckVersion(_ context.Context, orgID uuid.UUID, gateway string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.orgs = append(v.orgs, orgID)
	if v.err != nil {
		return v.err
	}
	return version.NewGatewayPolicy("1.5.0", v.override).Check(gateway)
}

func (v *versionFake) Heartbeat(ctx context.Context, instanceID uuid.UUID, gateway string, connectors, modules []string) error {
	held := heldStreams(v.hub) > 0
	v.mu.Lock()
	v.registered = append(v.registered, held)
	v.mu.Unlock()
	return v.Gateways.Heartbeat(ctx, instanceID, gateway, connectors, modules)
}

// set runs fn under the fake's lock to read or change its state.
func (v *versionFake) set(fn func(v *versionFake)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	fn(v)
}

func heldStreams(h *Hub) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.streams {
		n += len(set)
	}
	return n
}

func newVersionBench(t *testing.T, tune func(h *Hub)) (*bench, *versionFake, *syncBuffer) {
	t.Helper()
	v, logs := &versionFake{}, &syncBuffer{}
	b := newBenchTLS(t, tune, nil, func(d *Deps) {
		v.Gateways, d.Gateways = d.Gateways, v
		v.Sessions, d.Sessions = d.Sessions, v
		d.Logger = slog.New(slog.NewTextHandler(logs, nil))
	})
	v.hub = b.hub
	return b, v, logs
}

// opened opens a Connect stream of g that sends no heartbeat yet and waits
// until the server authenticated it.
func (g *gw) opened(t *testing.T, b *bench) *connect.BidiStreamForClient[gatewayv1.ConnectRequest, gatewayv1.ConnectResponse] {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	n := b.authCount()
	st := g.client.Connect(ctx)
	if err := st.Send(nil); err != nil { // the headers only
		t.Fatal(err)
	}
	eventually(t, func() bool { return b.authCount() > n }, "the stream to open")
	return st
}

// wantNothingDone asserts that no snapshot was built for pool, no heartbeat
// was handled and the hub holds no stream.
func wantNothingDone(t *testing.T, b *bench, pool uuid.UUID) {
	t.Helper()
	if n := b.f.buildCount(b.org, pool); n != 0 {
		t.Fatalf("%d snapshots built, want 0", n)
	}
	if n := heldStreams(b.hub); n != 0 {
		t.Fatalf("the hub holds %d streams, want 0", n)
	}
	b.f.with(func(f *fake) {
		if len(f.hbs) != 0 || len(f.settled) != 0 {
			t.Fatalf("Heartbeat %+v, Settle %+v, want no calls", f.hbs, f.settled)
		}
	})
}

// A gateway below the minimum is refused before it is registered: no
// snapshot, no heartbeat, and of its sessions only the lost ones that it does
// not run any more are settled.
func TestConnectRejectsUnsupportedGateway(t *testing.T) {
	b, v, logs := newVersionBench(t, nil)
	ok := b.instance(t, b.org, uuid.New()).connect(t, &gatewayv1.Heartbeat{Version: "1.3.0"})
	ok.next(t, 2*time.Second)
	ok.close()
	eventually(t, func() bool { return heldStreams(b.hub) == 0 }, "the accepted stream to end")
	b.f.with(func(f *fake) { f.hbs, f.settled = nil, nil })

	old, runs := b.instance(t, b.org, uuid.New()), []uuid.UUID{uuid.New(), uuid.New()}
	c := old.connect(t, &gatewayv1.Heartbeat{Version: "1.2.0", ActiveSessionIds: []string{runs[0].String(), runs[1].String()}})
	err := c.closed(t, 2*time.Second)
	wantCode(t, err, connect.CodeFailedPrecondition, "")
	if !strings.Contains(err.Message(), "gateway version 1.2 unsupported, minimum 1.3") {
		t.Fatalf("message %q", err.Message())
	}
	wantNothingDone(t, b, old.ID)
	v.set(func(v *versionFake) {
		if len(v.orgs) != 2 || v.orgs[1] != b.org {
			t.Fatalf("CheckVersion organizations %v, want that of the certificate", v.orgs)
		}
		if want := []endCall{{orgID: b.org, instanceID: old.InstanceID, active: runs}}; !reflect.DeepEqual(v.forgot, want) {
			t.Fatalf("ForgetLost %+v, want %+v", v.forgot, want)
		}
	})
	if out := string(logs.bytes()); !strings.Contains(out, `level=WARN msg="tunnel: gateway version refused" instance_id=`+old.InstanceID.String()+" version=1.2.0") {
		t.Fatalf("no refusal logged:\n%s", out)
	}
}

// A policy that cannot be read refuses the stream too, as a failure to retry.
func TestConnectVersionCheckFails(t *testing.T) {
	b, v, _ := newVersionBench(t, nil)
	v.set(func(v *versionFake) { v.err = apperr.ErrUnavailable })
	g := b.instance(t, b.org, uuid.New())
	wantCode(t, g.connect(t, &gatewayv1.Heartbeat{Version: "1.5.0"}).closed(t, 2*time.Second), connect.CodeUnavailable, "")
	wantNothingDone(t, b, g.ID)
	v.set(func(v *versionFake) {
		if len(v.forgot) != 0 {
			t.Fatalf("ForgetLost %+v, want no call", v.forgot)
		}
	})
}

// A silent gateway gets nothing and loses its stream.
func TestConnectWaitsFirstHeartbeat(t *testing.T) {
	b, _, _ := newVersionBench(t, func(h *Hub) { h.hbTimeout = 200 * time.Millisecond })
	g := b.instance(t, b.org, uuid.New())
	start := time.Now()
	_, err := g.opened(t, b).Receive()
	wantCode(t, err, connect.CodeUnavailable, "heartbeat timeout")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("closed after %v, want the shorter timeout of the hub", d)
	}
	wantNothingDone(t, b, g.ID)
	g.connect(t, &gatewayv1.Heartbeat{Version: "1.5.0"}).next(t, 2*time.Second)
}

// The wait lasts FirstHeartbeatTimeout, although a running stream may stay
// silent for longer.
func TestFirstHeartbeatLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hd := New(newFake().deps(), NewHub())
		ended := make(chan struct{})
		start := time.Now()
		_, err := hd.firstHeartbeat(t.Context(), func() (*gatewayv1.ConnectRequest, error) {
			<-ended
			return nil, context.Canceled
		})
		wantCode(t, err, connect.CodeUnavailable, "heartbeat timeout")
		if d := time.Since(start); d != 10*time.Second {
			t.Fatalf("waited %v, want 10s", d)
		}
		close(ended)
	})
}

// Shutdown does not wait for a stream without a heartbeat.
func TestConnectShutdownWhileWaiting(t *testing.T) {
	b, _, _ := newVersionBench(t, nil)
	st := b.instance(t, b.org, uuid.New()).opened(t, b)
	start := time.Now()
	b.hub.Shutdown()
	_, err := st.Receive()
	wantCode(t, err, connect.CodeUnavailable, "shutdown")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("shutdown reached the stream after %v", d)
	}
}

// A gateway that closes its side before the first heartbeat ends the stream
// without an error.
func TestConnectClosedBeforeHeartbeat(t *testing.T) {
	b, _, _ := newVersionBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	st := g.opened(t, b)
	if err := st.CloseRequest(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want a normal end", err)
	}
	wantNothingDone(t, b, g.ID)
}

// A message without a heartbeat is no first heartbeat: it neither passes the
// version check nor ends the sessions it does not name.
func TestConnectEmptyFirstMessage(t *testing.T) {
	b, _, _ := newVersionBench(t, nil)
	st := b.instance(t, b.org, uuid.New()).opened(t, b)
	for _, m := range []*gatewayv1.ConnectRequest{{}, {Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{Version: "1.5.0"}}}} {
		if err := st.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	if m, err := st.Receive(); err != nil || m.GetSnapshot() == nil {
		t.Fatalf("got %v, %v, want the snapshot", m, err)
	}
	eventually(t, func() (ok bool) {
		b.f.with(func(f *fake) { ok = len(f.settled) > 0 })
		return ok
	}, "the heartbeat")
	b.f.with(func(f *fake) {
		if len(f.hbs) != 1 || f.hbs[0].version != "1.5.0" || len(f.settled) != 1 {
			t.Fatalf("Heartbeat %+v, Settle %+v, want only those of the heartbeat", f.hbs, f.settled)
		}
	})
}

// The payload of the first heartbeat is handled once, with the stream registered.
func TestConnectFirstHeartbeatOnce(t *testing.T) {
	b, v, _ := newVersionBench(t, nil)
	c := b.instance(t, b.org, uuid.New()).connect(t, &gatewayv1.Heartbeat{Version: "1.5.0",
		Counters: []*gatewayv1.SessionCounters{{SessionId: uuid.NewString(), BytesUp: 1}},
		Denials:  []*gatewayv1.Denial{{Resource: "web", Reason: "auth_failed"}}})
	c.next(t, 2*time.Second)
	if err := c.send(&gatewayv1.Heartbeat{Version: "1.5.0"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() (ok bool) { // heartbeats are handled in order: the second ends the first
		b.f.with(func(f *fake) { ok = len(f.settled) >= 2 })
		return ok
	}, "the second heartbeat")
	b.f.with(func(f *fake) {
		if len(f.hbs) != 2 || len(f.beat.counters) != 1 || len(f.beat.denials) != 1 {
			t.Fatalf("Heartbeat %d, UpdateCounters %d, Deny %d calls, want 2, 1, 1", len(f.hbs), len(f.beat.counters), len(f.beat.denials))
		}
	})
	v.set(func(v *versionFake) {
		if !v.registered[0] {
			t.Fatal("the first heartbeat was handled before the stream was registered")
		}
	})
}

// A refused gateway that dials again connects once the minimum allows it.
func TestConnectAfterPolicyChange(t *testing.T) {
	b, v, _ := newVersionBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	hb := &gatewayv1.Heartbeat{Version: "1.2.0"}
	wantCode(t, g.connect(t, hb).closed(t, 2*time.Second), connect.CodeFailedPrecondition, "")
	v.set(func(v *versionFake) { v.override = "1.2.0" })
	g.connect(t, hb).next(t, 2*time.Second)
}
