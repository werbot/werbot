package app

import (
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// use runs one of sshWays on resource name as alice within 15 s.
func (s *stack) use(t *testing.T, name, way string) error {
	t.Helper()
	c, _, err := s.dial(s.gwSSH, "alice+"+name, s.key)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	defer time.AfterFunc(15*time.Second, func() { _ = c.Close() }).Stop()
	return sshWays[way](c, s.target.EchoAddr)
}

// addSSH creates the ssh resource name at host:port in the pool "local".
func (s *stack) addSSH(t *testing.T, pool uuid.UUID, name, host string, port uint32) uuid.UUID {
	t.Helper()
	id := s.createResource(t, pool, name, "ssh", &sshv1.Config{Host: host, Port: port, Login: "root",
		PortForwarding: true, RemoteForwarding: true}, s.target.Password, true)
	s.resourceReady(t, name)
	return id
}

// refusedText is what the user of a resource on the server's own host reads.
const refusedText = "This gateway does not open targets on the server's own host or its database host, contact your administrator"

// The embedded gateway reaches no ssh target on the server's own host, by
// address or by name, in any kind of session, and starts no session for it.
// With the opt-in the same resources work.
func TestEmbeddedGatewaySSHLocalTargets(t *testing.T) {
	names := startNames(t)
	for _, allowed := range []bool{true, false} {
		t.Run(map[bool]string{true: "opt-in", false: "default"}[allowed], func(t *testing.T) {
			pool, url := dbtest.New(t)
			s := embeddedStack(t, pool, url, allowed)
			local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
			sshtest.SFTPServer(t)
			s.target = sshtest.StartTarget(t, "target-secret", nil, sshtest.SFTP(t.TempDir()))
			tap := connectortest.NewTap(t, s.target.Addr)
			_, port := hostPort(t, tap.Addr)
			port6 := relayOn(t, netip.IPv6Loopback(), tap.Addr)
			names.set("inside.example.test.", ownHost)
			ids := map[string]uuid.UUID{}
			for name, at := range map[string]struct {
				host string
				port uint32
			}{"literal": {"127.0.0.1", port}, "mapped": {"::ffff:127.0.0.1", port}, "unspecified": {"0.0.0.0", port},
				"v6": {"::1", port6}, "localhost": {"localhost", port}, "name": {"inside.example.test", port}} {
				ids[name] = s.addSSH(t, local, name, at.host, at.port)
				for way := range sshWays {
					before := tap.State().Accepted
					err := s.use(t, name, way)
					t.Logf("%s, %s: %v", name, way, err)
					if allowed {
						assert.NoError(t, err, "%s, %s", name, way)
						assert.Greater(t, tap.State().Accepted, before, "%s, %s", name, way)
						continue
					}
					assert.Error(t, err, "%s, %s", name, way)
				}
			}
			if allowed {
				return
			}
			for name, id := range ids {
				s.requireRefused(t, name, id)
				assert.Zero(t, sessionCount(t, s, id), "%s: refused before StartSession", name)
			}
			assert.Zero(t, tap.State().Accepted, "no connection reached the server's own host")
		})
	}
}

// requireRefused checks who learns what about the refused resource name: its
// user the reason, an admin the setting, both without an address, and the
// open endpoints nothing.
func (s *stack) requireRefused(t *testing.T, name string, id uuid.UUID) {
	t.Helper()
	out, code := s.exec(t, s.gwSSH, "alice+"+name, "echo hi")
	assert.Equal(t, refusedText+"\r\n", out, name)
	assert.Equal(t, 1, code, name)

	var h *werbotv1.ResourceHealth
	require.Eventually(t, func() bool { // a pass every minute
		res, err := s.api.res.GetResource(t.Context(), connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
		if err != nil {
			return false
		}
		h = res.Msg.GetResource().GetHealth()
		return h.GetState() == werbotv1.ResourceHealth_STATE_UNHEALTHY
	}, 100*time.Second, 500*time.Millisecond, name)
	assert.Equal(t, "target is not allowed: own or database host of the server, see WERBOT_LOCAL_POOL_ALLOW_LOOPBACK", h.GetError(), name)

	for _, path := range []string{"/healthz", "/readyz"} {
		res, err := http.Get(s.url + path) //nolint:noctx // test request
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		require.NoError(t, err)
		assert.NotContains(t, string(body), id.String(), path)
		assert.NotContains(t, string(body), "LOOPBACK", path)
	}
}

// A target on the address of the server's database is refused at every port,
// also when that address is not a loopback one. The opt-in opens it.
func TestEmbeddedGatewaySSHDatabaseHost(t *testing.T) {
	own := privateAddr(t)
	for _, allowed := range []bool{true, false} {
		t.Run(map[bool]string{true: "opt-in", false: "default"}[allowed], func(t *testing.T) {
			pool, dbURL := dbtest.New(t)
			u, err := url.Parse(dbURL)
			require.NoError(t, err)
			u.Host = netip.AddrPortFrom(own, uint16(relayOn(t, own, u.Host))).String() //nolint:gosec // a port
			s := embeddedStack(t, pool, u.String(), allowed)
			local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
			s.target = sshtest.StartTarget(t, "target-secret", nil)
			tap := connectortest.NewTap(t, s.target.Addr)
			id := s.addSSH(t, local, "db", own.String(), relayOn(t, own, tap.Addr))
			if allowed {
				require.NoError(t, s.use(t, "db", "exec"))
				return
			}
			require.Error(t, s.use(t, "db", "exec"))
			require.Zero(t, sessionCount(t, s, id))
			require.Zero(t, tap.State().Accepted)
		})
	}
}

// A name that resolves to an allowed address when the session opens and to
// the server's own host when the gateway connects is refused at the connect.
// The allowed address itself works, with a forward to the target's own host.
func TestEmbeddedGatewaySSHNameChangesAddress(t *testing.T) {
	own := privateAddr(t)
	names := startNames(t)
	pool, url := dbtest.New(t)
	s := embeddedStack(t, pool, url, false)
	local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
	s.target = sshtest.StartTarget(t, "target-secret", nil)
	tap := connectortest.NewTap(t, s.target.Addr) // listens on loopback only
	_, port := hostPort(t, tap.Addr)

	names.set("lan.example.test.", own)
	s.addSSH(t, local, "lan", "lan.example.test", relayOn(t, own, s.target.Addr))
	require.NoError(t, s.use(t, "lan", "exec"))
	require.NoError(t, s.use(t, "lan", "local forward"), "the target opens the forward, not the gateway")

	names.set("moves.example.test.", own)
	s.addSSH(t, local, "moves", "moves.example.test", port)
	names.set("moves.example.test.", own, ownHost) // one answer, then the other
	for range 2 {
		out, code := s.exec(t, s.gwSSH, "alice+moves", "echo hi")
		require.Equal(t, refusedText+"\r\n", out)
		require.Equal(t, 1, code)
	}
	require.Positive(t, names.answered("moves.example.test.", ownHost), "the name moved")
	require.Zero(t, tap.State().Accepted, "no connection reached the server's own host")
}

var ownHost = netip.MustParseAddr("127.0.0.1")

// privateAddr is a private IPv4 address of this machine.
func privateAddr(t *testing.T) netip.Addr {
	t.Helper()
	as, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && p.Addr().IsPrivate() {
			return p.Addr()
		}
	}
	t.Skip("no private IPv4 address")
	return netip.Addr{}
}

// relayOn listens on a free port of addr and relays to target.
func relayOn(t *testing.T, addr netip.Addr, target string) uint32 {
	t.Helper()
	ln, err := net.Listen("tcp", netip.AddrPortFrom(addr, 0).String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close() //nolint:errcheck // test relay
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close() //nolint:errcheck // test relay
				go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	_, port := hostPort(t, ln.Addr().String())
	return port
}
