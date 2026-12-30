package gateway

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

func TestDenyLocalTargets(t *testing.T) {
	g := localGuard{deny: true}
	ctx := t.Context()
	for _, addr := range []string{
		"127.0.0.1:5432", "127.1.2.3:5432", "[::1]:5432", "[::ffff:127.0.0.1]:5432",
		"169.254.169.254:80", "169.254.1.1:80", "[fe80::1]:22", "[fe80::1%lo0]:22", "0.0.0.0:22", "[::]:22",
		"[ff01::1]:53", "[ff02::fb]:5353", "224.0.0.251:5353", "239.1.1.1:53",
	} {
		require.ErrorIs(t, g.control(ctx, "udp", addr, nil), ErrTargetNotAllowed, addr)
	}
	for _, addr := range []string{"10.0.0.5:5432", "192.0.2.1:53", "[2001:db8::1]:443"} {
		require.NoError(t, g.control(ctx, "tcp", addr, nil), addr)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close() //nolint:errcheck // test listener
	deny := g.dialer()
	for _, addr := range []string{ln.Addr().String(), "localhost:1"} {
		c, err := deny(ctx, "tcp", addr)
		require.ErrorIs(t, err, ErrTargetNotAllowed, addr)
		require.Nil(t, c)
	}
	c, err := deny(ctx, "udp", "127.0.0.1:53")
	require.ErrorIs(t, err, ErrTargetNotAllowed, "udp too")
	require.Nil(t, c)

	c, err = localGuard{}.dialer()(ctx, "tcp", ln.Addr().String())
	require.NoError(t, err, "the flag off allows loopback")
	require.NoError(t, c.Close())
}

// The server's database host is refused at whatever it resolves to; a host that
// does not resolve refuses every target (fail closed).
func TestDenyDatabaseHost(t *testing.T) {
	ctx := t.Context()
	g := localGuard{deny: true, hosts: []string{"10.1.2.3"}}
	require.ErrorIs(t, g.control(ctx, "tcp", "10.1.2.3:5432", nil), ErrTargetNotAllowed)
	require.ErrorIs(t, g.control(ctx, "tcp", "[::ffff:10.1.2.3]:22", nil), ErrTargetNotAllowed)
	require.NoError(t, g.control(ctx, "tcp", "10.1.2.4:5432", nil))
	require.ErrorIs(t, g.allowHost(ctx, "10.1.2.3"), ErrTargetNotAllowed)
	require.NoError(t, g.allowHost(ctx, "10.1.2.4"))

	g.hosts = []string{"db.invalid"}
	require.ErrorIs(t, g.allowIPs(ctx, netip.MustParseAddr("10.1.2.4")), ErrTargetNotAllowed)

	g.deny = false
	require.NoError(t, g.allowHost(ctx, "10.1.2.3"), "off: nothing is checked")
}

const (
	wantLocalText   = "This gateway does not open targets on the server's own host or its database host, contact your administrator"
	wantLocalHealth = "target is not allowed: own or database host of the server, see WERBOT_LOCAL_POOL_ALLOW_LOOPBACK"
)

// Whoever may use a resource on the server's own host reads why it does not
// open, before and after the start, never the address. A target outside the
// endpoint reads like a denied resource.
func TestLocalTargetText(t *testing.T) {
	g := localGuard{deny: true, hosts: []string{"10.1.2.3"}}
	for _, ip := range []string{"127.0.0.1", "::1", "169.254.169.254", "10.1.2.3"} {
		err := g.allowIPs(t.Context(), netip.MustParseAddr(ip))
		require.ErrorIs(t, err, ErrTargetNotAllowed, ip)
		require.Equal(t, wantLocalText, openText(err, "srv", KindExec, nil), ip)
		require.Equal(t, wantLocalText, runText(err, "srv"), ip)
		require.Equal(t, "denied", streamCloseReason(err), ip)
		require.Equal(t, "target_not_allowed", denialReason(err), ip)
	}
	g.hosts = []string{"db.invalid"} // not known to be local: the setting is not the cause
	err := g.allowIPs(t.Context(), netip.MustParseAddr("10.1.2.4"))
	require.Equal(t, "Access denied", openText(err, "srv", KindExec, nil))
	require.NotEqual(t, wantLocalHealth, failed(err).err)
	require.Equal(t, "Access denied", openText(ErrTargetNotAllowed, "srv", KindStream, nil))
	require.Equal(t, "Connection to srv failed", runText(ErrTargetNotAllowed, "srv"))
}

// A session to a link-local address is refused at Open, or at the connect when
// the name moved there. The dialer is replaced: nothing connects for real.
func TestOpenRefusesLinkLocal(t *testing.T) {
	const metadata = "169.254.169.254"
	e := newPlainEnv(t)
	e.f.setPolicy(e.plainSnapshot(t, plainPolicies, "v2", func(s *gatewayv1.Snapshot) {
		for _, r := range s.GetResources() {
			if r.GetName() == "pg" {
				r.ConfigJson = []byte(strconv.Quote(metadata))
			}
		}
	}))
	e.p.guard = localGuard{deny: true}
	var dialed []string
	e.p.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return nil, e.p.guard.control(ctx, "tcp", address, nil)
	}
	_, err := e.p.Open(t.Context(), e.target(KindStream, "pg:5432"))
	require.ErrorIs(t, err, ErrTargetNotAllowed)
	require.Zero(t, e.p.active.used())
	e.f.with(func(f *fakeControl) { require.Zero(t, f.startCalls) })
	require.Empty(t, dialed)

	e.p.guard.deny = false // control: only the check refused it
	s, err := e.p.Open(t.Context(), e.target(KindStream, "pg:5432"))
	require.NoError(t, err)
	e.p.guard.deny = true
	_, err = s.Dial(t.Context(), "tcp", metadata+":5432")
	require.ErrorIs(t, err, ErrTargetNotAllowed)
	require.Equal(t, []string{metadata + ":5432"}, dialed)
}

// localHealthEnv is the prober of an embedded gateway over rs whose TCP
// connects all succeed, with its log.
func localHealthEnv(t *testing.T, deny bool, rs ...Resource) (*prober, *dialLog, *bytes.Buffer) {
	t.Helper()
	var log bytes.Buffer
	p := newPipeline(&fakeControl{connected: true}, Config{DenyLocalTargets: deny}, slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(p.stopNow)
	d := &dialLog{}
	p.health.dial = d.dial
	p.health.policy = func() *Policy { return &Policy{resources: rs} }
	return p.health, d, &log
}

// The operator's log names each resource that does not open, with the setting,
// once until it opens again; the health says unhealthy and names the setting.
// Neither has the address, and the probe makes no connection.
func TestHealthNamesLocalTargets(t *testing.T) {
	rs := []Resource{hres(1, "hprobe", "127.0.0.1"), hres(2, "hprobe", "10.0.0.1")}
	h, d, log := localHealthEnv(t, true, rs...)
	h.pass(t.Context(), uid(0), nil)
	require.Equal(t, []string{"10.0.0.1:2000", "10.0.0.1:22"}, d.take())
	got := map[string]string{}
	for _, r := range h.take() {
		got[r.GetResourceId()] = r.GetError()
	}
	require.Equal(t, map[string]string{uid(1).String(): wantLocalHealth, uid(2).String(): ""}, got)

	require.Equal(t, 1, strings.Count(log.String(), "\n"), "one line for each refused resource: %s", log)
	for _, want := range []string{"level=WARN", "resource=r1 ", "resource_id=" + uid(1).String(), "WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true"} {
		require.Contains(t, log.String(), want)
	}
	require.NotContains(t, log.String(), "127.0.0.1")

	log.Reset()
	h.pass(t.Context(), uid(0), nil)
	require.Empty(t, log.String(), "not again in the next pass")
	rs[0].Config = hres(1, "hprobe", "10.0.0.2").Config
	h.pass(t.Context(), uid(0), nil)
	rs[0].Config = hres(1, "hprobe", "127.0.0.1").Config
	h.pass(t.Context(), uid(0), nil)
	require.Equal(t, 1, strings.Count(log.String(), "resource=r1 "), "it opened in between")
}

// A name that moves to a refused address after the look-up is refused at the
// connect of the probe, with the same text for a type with a Prober.
func TestHealthRefusedAtConnect(t *testing.T) {
	refuse := func(ctx context.Context) error {
		return fmt.Errorf("probe: %w", localGuard{deny: true}.control(ctx, "tcp", "127.0.0.1:22", nil))
	}
	h, _ := healthEnv(func(ctx context.Context, _ string) error { return refuse(ctx) })
	h.probeDial = func(ctx context.Context, _, _ string) (net.Conn, error) { return nil, refuse(ctx) }
	for _, probe := range []Prober{nil, preConn{}} {
		require.Equal(t, healthResult{err: wantLocalHealth}, h.check(t.Context(), probeTarget{host: "moves.test", ports: []uint16{22}, probe: probe}))
	}
}

// A gateway without the check probes the same address and logs nothing.
func TestHealthLocalTargetsAllowed(t *testing.T) {
	h, d, log := localHealthEnv(t, false, hres(1, "hprobe", "127.0.0.1"))
	h.pass(t.Context(), uid(0), nil)
	require.Equal(t, []string{"127.0.0.1:2000", "127.0.0.1:22"}, d.take())
	require.Len(t, h.take(), 1)
	require.Empty(t, log.String())
}
