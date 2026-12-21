package tunnel

import (
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/tlsca"
)

// cachedBench is a bench whose hub listens (Resync ran).
func cachedBench(t *testing.T) *bench {
	t.Helper()
	b := newBench(t, nil)
	b.hub.Resync()
	return b
}

// call makes one unary RPC; the unknown login gets NotFound once mTLS passed.
func (g *gw) call(t *testing.T) error {
	t.Helper()
	_, err := g.client.AuthenticateUser(ctx, connect.NewRequest(&gatewayv1.AuthenticateUserRequest{
		By: &gatewayv1.AuthenticateUserRequest_Login{Login: "nobody"}, ClientIp: "10.0.0.1"}))
	return err
}

func (b *bench) authCount() int {
	var n int
	b.f.with(func(f *fake) { n = len(f.auths) })
	return n
}

func TestAuthCacheHitSkipsDB(t *testing.T) {
	b := cachedBench(t)
	g := b.instance(t, b.org, uuid.New())
	for range 3 {
		wantCode(t, g.call(t), connect.CodeNotFound, "")
	}
	if n := b.authCount(); n != 1 {
		t.Fatalf("Authenticate calls = %d, want 1", n)
	}
}

func TestAuthCacheOffWithoutListen(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	if n := b.authCount(); n != 2 {
		t.Fatalf("Authenticate calls = %d, want 2 before the first LISTEN", n)
	}
}

func TestAuthCacheDroppedByNotify(t *testing.T) {
	for name, payload := range map[string]func(org uuid.UUID) string{
		"org": func(org uuid.UUID) string { return org.String() },
		"all": func(uuid.UUID) string { return "*" },
	} {
		t.Run(name, func(t *testing.T) {
			b := cachedBench(t)
			g := b.instance(t, b.org, uuid.New())
			other := b.instance(t, uuid.New(), uuid.New())
			wantCode(t, g.call(t), connect.CodeNotFound, "")
			wantCode(t, other.call(t), connect.CodeNotFound, "")

			// The instance is deleted (or revoked, or its pool deleted): the row is gone.
			b.f.with(func(f *fake) { delete(f.instances, g.InstanceID) })
			b.hub.OrgChanged(payload(b.org))
			wantCode(t, g.call(t), connect.CodeUnauthenticated, "")
			wantCode(t, other.call(t), connect.CodeNotFound, "")
			want := 3
			if name == "all" {
				want = 4
			}
			if n := b.authCount(); n != want {
				t.Fatalf("Authenticate calls = %d, want %d", n, want)
			}
		})
	}
}

func TestAuthCacheRenewedSerialMisses(t *testing.T) {
	b := cachedBench(t)
	g := b.instance(t, b.org, uuid.New())
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	cert, serial := b.clientCert(t, tlsca.GatewayCN(g.ID, g.InstanceID))
	renewed := &gw{Gateway: g.Gateway, serial: serial, client: b.clientFor(t, cert, nil)}

	wantCode(t, renewed.call(t), connect.CodeNotFound, "")
	b.f.with(func(f *fake) {
		if len(f.auths) != 2 || f.auths[1].serial != serial {
			t.Fatalf("Authenticate calls = %+v, want the new serial checked on the DB", f.auths)
		}
	})
	// The new serial replaced the entry: the old one goes to the DB again,
	// which refuses it once the new one was used (first-use semantics).
	b.f.with(func(f *fake) { f.authErr[g.InstanceID] = apperr.ErrUnauthenticated })
	wantCode(t, g.call(t), connect.CodeUnauthenticated, "")
}

func TestAuthCacheFlushedOnListenLoss(t *testing.T) {
	b := cachedBench(t)
	g := b.instance(t, b.org, uuid.New())
	wantCode(t, g.call(t), connect.CodeNotFound, "")

	b.hub.ListenLost()
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	if n := b.authCount(); n != 3 {
		t.Fatalf("Authenticate calls = %d, want 3: no cache while LISTEN is down", n)
	}

	b.hub.Resync()
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	if n := b.authCount(); n != 4 {
		t.Fatalf("Authenticate calls = %d, want 4: cache back after LISTEN", n)
	}

	b.hub.Resync() // a reconnect may have lost notifications
	wantCode(t, g.call(t), connect.CodeNotFound, "")
	if n := b.authCount(); n != 5 {
		t.Fatalf("Authenticate calls = %d, want 5: reconnect flushes", n)
	}
}

func TestAuthCacheTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := authCache{listening: true}
		g := Gateway{ID: uuid.New(), InstanceID: uuid.New(), OrgID: uuid.New(), CertSerial: "a"}
		_, gen, _ := c.get(g.ID, g.InstanceID, "a")
		c.put(gen, "a", g)
		time.Sleep(authCacheTTL - time.Nanosecond)
		if _, _, ok := c.get(g.ID, g.InstanceID, "a"); !ok {
			t.Fatal("the check expired before authCacheTTL")
		}
		time.Sleep(time.Nanosecond)
		if _, _, ok := c.get(g.ID, g.InstanceID, "a"); ok {
			t.Fatal("the check lived past authCacheTTL")
		}
	})
}

// A check that started before a change notification is not stored.
func TestAuthCacheInFlightCheckNotStored(t *testing.T) {
	c := authCache{listening: true}
	org := uuid.New()
	g := Gateway{ID: uuid.New(), InstanceID: uuid.New(), OrgID: org, CertSerial: "a"}
	_, gen, ok := c.get(g.ID, g.InstanceID, "a")
	if ok {
		t.Fatal("hit on an empty cache")
	}
	c.drop(org)
	c.put(gen, "a", g)
	if _, _, ok := c.get(g.ID, g.InstanceID, "a"); ok {
		t.Fatal("a check from before the notification was cached")
	}
	// Only the current serial is cached, never the previous one.
	_, gen, _ = c.get(g.ID, g.InstanceID, "old")
	c.put(gen, "old", g)
	if _, _, ok := c.get(g.ID, g.InstanceID, "old"); ok {
		t.Fatal("a check under the previous serial was cached")
	}
}

// An instance revoked while the server waits for its first heartbeat gets no
// snapshot: before the stream is registered its notification finds nothing to
// close, and until it arrives the cache still answers for the instance.
func TestConnectRevokedWhileWaiting(t *testing.T) {
	for name, c := range map[string]struct{ listening, notifyFirst bool }{
		"notified before registration": {true, true},
		"notified after registration":  {true, false},
		"listen down":                  {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := cachedBench(t)
			if !c.listening {
				b.hub.ListenLost()
			}
			g := b.instance(t, b.org, uuid.New())
			cached := func() bool { _, _, ok := b.hub.auth.get(g.ID, g.InstanceID, g.serial); return ok }
			st := g.opened(t, b)
			if c.listening {
				eventually(t, cached, "the cached check")
			}
			b.f.with(func(f *fake) { f.authErr[g.InstanceID] = apperr.ErrUnauthenticated })
			if c.notifyFirst {
				b.hub.OrgChanged(b.org.String())
			}
			if got := cached(); got != (c.listening && !c.notifyFirst) {
				t.Fatalf("cached = %v before the heartbeat", got)
			}
			if err := st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{Version: "1.5.0"}}}); err != nil {
				t.Fatal(err)
			}
			m, err := st.Receive()
			if m.GetSnapshot() != nil {
				t.Fatal("a revoked instance got a snapshot")
			}
			wantCode(t, err, connect.CodeUnauthenticated, "")
			eventually(t, func() bool { return heldStreams(b.hub) == 0 }, "the stream to leave the hub")
			wantNothingDone(t, b, g.ID)
		})
	}
}
