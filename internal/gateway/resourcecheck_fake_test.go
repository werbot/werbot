package gateway

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/werbot/werbot/internal/connector"
)

func init() {
	// "rescheck": a type whose connector checks its resources through rcFake; the
	// config string is the endpoint host.
	connector.Register(connector.Type{Name: "rescheck", NewConfig: func() proto.Message { return &wrapperspb.StringValue{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"rescheck.connect"},
		Kinds: []connector.Kind{connector.KindStream}, PrimaryCheck: true,
		Endpoint: func(cfg proto.Message) connector.Endpoint {
			return connector.Endpoint{Host: cfg.(*wrapperspb.StringValue).GetValue(), Ports: []connector.PortRange{{Port: 6443}}}
		}})
}

// rcConn is the "rescheck" connector: a readonly check as "rocheck" has, and
// CheckResource through rc.
type rcConn struct{ roConn }

func (rcConn) CheckResource(ctx context.Context, r Resource, in ResourceCheckInput) ResourceCheck {
	return rc.check(ctx, r, in)
}

// rcFake records the checks of the "rescheck" type and answers with answer.
type rcFake struct {
	mu            sync.Mutex
	answer        func(ctx context.Context, r Resource) ResourceCheck
	running, peak int
	checks        []rcCall
}

type rcCall struct {
	id uuid.UUID
	in ResourceCheckInput
}

var rc = &rcFake{}

// useRC resets rc to answer with answer. Its connector is registered for t only:
// TestRegisterConnector lists those of the package.
func useRC(t *testing.T, answer func(ctx context.Context, r Resource) ResourceCheck) *rcFake {
	t.Helper()
	if _, ok := LookupConnector("rescheck"); !ok {
		RegisterConnector(rcConn{roConn{funcConn{typ: "rescheck", kinds: []Kind{KindStream}}}})
		t.Cleanup(func() {
			connMu.Lock()
			defer connMu.Unlock()
			delete(connRegs, "rescheck")
		})
	}
	rc.set(answer)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.running, rc.peak, rc.checks = 0, 0, nil
	return rc
}

// always answers every check with res.
func always(res ResourceCheck) func(context.Context, Resource) ResourceCheck {
	return func(context.Context, Resource) ResourceCheck { return res }
}

func (f *rcFake) set(answer func(ctx context.Context, r Resource) ResourceCheck) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func (f *rcFake) check(ctx context.Context, r Resource, in ResourceCheckInput) ResourceCheck {
	f.mu.Lock()
	f.running++
	f.peak = max(f.peak, f.running)
	f.checks = append(f.checks, rcCall{r.ID, in})
	answer := f.answer
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	return answer(ctx, r)
}

func (f *rcFake) calls() []rcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rcCall(nil), f.checks...)
}

func (f *rcFake) maxRunning() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

// rcres is a "rescheck" resource uid(n) with the configuration version.
func rcres(n int, config int64) Resource {
	return Resource{ID: uid(n), Name: "c" + strconv.Itoa(n), Type: "rescheck", Config: []byte(strconv.Quote("10.0.2." + strconv.Itoa(n))),
		AgentReadonly: "none", ConfigVersion: config}
}

// rcEnv is a prober of rs with the checks of a probeCreds, whose primary
// credential is "primary-pw", version 5. dials are the TCP probes.
type rcEnv struct {
	*roEnv
	dials *dialLog
}

func newRCEnv(rs ...Resource) *rcEnv {
	e := &rcEnv{newROEnv(rs...), &dialLog{fail: map[string]error{}}}
	e.h.dial = e.dials.dial
	e.creds.set(func(c *probeCreds) { c.primary = Secret{Kind: "password", Value: []byte("primary-pw")} })
	noDial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial in tests") }
	plain := func(_ context.Context, secs []Secret) ([]Secret, int, error) { return secs, -1, nil }
	e.h.checks = newResourceChecks(e.creds.get, plain, noDial, true)
	return e
}

// beat is one probe pass, its checks and the next heartbeat's only result.
func (e *rcEnv) beat(t *testing.T) reported {
	t.Helper()
	e.pass(t.Context())
	return e.taken(t)
}

// taken is the only result of the next heartbeat.
func (e *rcEnv) taken(t *testing.T) reported {
	t.Helper()
	synctest.Wait()
	hs := e.h.take()
	if len(hs) != 1 {
		t.Fatalf("%d results in the heartbeat, want 1", len(hs))
	}
	return reported{hs[0].GetOk(), hs[0].GetError(), hs[0].GetWarnings(), hs[0].GetVersion()}
}

// reported is what a heartbeat says of a resource.
type reported struct {
	ok       bool
	err      string
	warnings []string
	version  string
}
