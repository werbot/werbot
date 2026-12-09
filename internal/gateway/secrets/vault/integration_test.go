package vault

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

// Tests against the real OpenBao and Vault of deploy/e2e/vault.yaml: run
// make e2e-vault; without -openbao and -vault every subtest is skipped.

// wantValue compares a fetched value without printing it.
func wantValue(t *testing.T, got []byte, err error, want string) {
	t.Helper()
	require.NoError(t, err)
	if string(got) != want {
		t.Fatal("the fetched value differs from the stored one")
	}
}

// put writes {password: v} to secret/<path> (KV v2) in the root namespace.
func (s *stand) put(t *testing.T, path, v string) {
	s.root(t, "", http.MethodPost, "secret/data/"+path, obj{"data": obj{"password": v}})
}

func TestIntegrationAuthMethods(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		want := rand.Text()
		s.put(t, "app", want)
		for _, m := range []string{"jwt", "kubernetes", "approle", "token"} {
			t.Run(m, func(t *testing.T) {
				st, a := s.login(m)
				p := newProvider(t, nil)
				for range 2 {
					v, err := fetch(t, p, st, a, "secret/app#password", want)
					wantValue(t, v, err, want)
				}
				require.EqualValues(t, 1, a.n.Load(), "one login for two fetches")
			})
		}
	})
}

func TestIntegrationKV(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		old, cur, v1 := rand.Text(), rand.Text(), rand.Text()
		kv := "kv-" + rand.Text() // version 1 is this run's, also on a reused stand
		s.put(t, kv, old)
		s.put(t, kv, cur)
		s.root(t, "", http.MethodPost, "kv1/app", obj{"password": v1})
		s.put(t, "deleted", rand.Text())
		s.root(t, "", http.MethodDelete, "secret/data/deleted", nil)
		st, a := s.login("token")
		p := newProvider(t, nil)
		for ref, want := range map[string]string{"secret/" + kv + "#password?version=1": old, "secret/" + kv + "#password": cur, "kv1/app#password": v1} {
			v, err := fetch(t, p, st, a, ref, old, cur, v1)
			wantValue(t, v, err, want)
		}
		for _, ref := range []string{
			"kv1/app#password?version=1", // version on KV v1
			"secret/" + kv + "#nokey",
			"secret/nopath#password",
			"secret/deleted#password", // the latest version is deleted
			"nomount/app#password",
		} {
			_, err := fetch(t, p, st, a, ref, old, cur, v1)
			require.ErrorIs(t, err, secrets.ErrNotFound, ref)
		}
	})
}

// TestIntegrationMountConfirmed: a mount is read only after Vault confirms a
// KV mount at exactly <mount>/ (Ruling T6-c); a lookup refused after one
// relogin and an answer over 1 MiB are not found (Rulings T6-d, T6-b).
func TestIntegrationMountConfirmed(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		big := strings.Repeat("v", maxAnswer)
		s.put(t, "big", big)
		rec := &recRT{}
		p := newProvider(t, rec)
		st, a := s.login("token")

		_, err := fetch(t, p, st, a, "notkv/keys/k#name") // transit, readable by the policy
		require.ErrorIs(t, err, secrets.ErrNotFound)
		require.NotContains(t, rec.seen(), "/v1/notkv/keys/k")

		_, err = fetch(t, p, st, a, "denied/app#password") // KV outside the policy: the lookup is a 403
		require.ErrorIs(t, err, secrets.ErrNotFound)
		require.EqualValues(t, 2, a.n.Load(), "one relogin")
		require.NotContains(t, rec.seen(), "/v1/denied/data/app")

		_, err = fetch(t, p, st, a, "secret/big#password", big)
		require.ErrorIs(t, err, secrets.ErrNotFound)
	})
}

// TestIntegrationReservedMounts: a reference into Vault's own paths is
// refused before any request (Ruling T6-a), even for a token that may read them.
func TestIntegrationReservedMounts(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		rec := &recRT{}
		p := newProvider(t, rec)
		st, a := s.login("token")
		a.material = "root"
		for _, ref := range []string{"auth/token/lookup-self#id", "sys/internal/ui/mounts/secret#type", "identity/entity/name/x#id", "cubbyhole/app#password"} {
			_, err := fetch(t, p, st, a, ref)
			require.ErrorIs(t, err, secrets.ErrNotFound, ref)
		}
		require.Empty(t, rec.seen(), "no request reached the server")
		require.Zero(t, a.n.Load())
	})
}

// TestIntegrationNamespace: inside an OpenBao namespace the mount lookup
// answers <mount>/ and the value is read; a child namespace's name used as a
// mount is refused before any request under it (Ruling T6-c).
func TestIntegrationNamespace(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		if s.name == "vault" {
			t.Skip("Vault community edition has no namespaces (enterprise-only feature)")
		}
		want := rand.Text()
		s.root(t, "", http.MethodPost, "sys/namespaces/team-a", nil)
		s.root(t, "team-a", http.MethodPost, "sys/mounts/secret", obj{"type": "kv", "options": obj{"version": "2"}})
		s.root(t, "team-a", http.MethodPost, "sys/policies/acl/werbot-read", obj{"policy": policy})
		s.root(t, "team-a", http.MethodPost, "secret/data/ns-only", obj{"data": obj{"password": want}})
		nsTok, _ := s.root(t, "team-a", http.MethodPost, "auth/token/create", obj{"policies": []string{"werbot-read"}, "ttl": "1h"})["client_token"].(string)
		require.Equal(t, "secret/", s.root(t, "team-a", http.MethodGet, "sys/internal/ui/mounts/secret", nil)["path"])

		st, a := s.login("token")
		st.Namespace, a.material = "team-a", nsTok
		v, err := fetch(t, newProvider(t, nil), st, a, "secret/ns-only#password", want)
		wantValue(t, v, err, want)

		st, a = s.login("token") // the root namespace has no such secret
		_, err = fetch(t, newProvider(t, nil), st, a, "secret/ns-only#password", want)
		require.ErrorIs(t, err, secrets.ErrNotFound)

		// the child namespace's path answers a root token directly
		require.NotEmpty(t, s.root(t, "", http.MethodGet, "team-a/auth/token/lookup-self", nil))
		rec := &recRT{}
		st, a = s.login("token")
		st.KVMounts, a.material = map[string]int{"team-a": 1}, "root"
		_, err = fetch(t, newProvider(t, rec), st, a, "team-a/auth/token/lookup-self#id")
		require.ErrorIs(t, err, secrets.ErrNotFound)
		for _, path := range rec.seen() {
			require.False(t, strings.HasPrefix(path, "/v1/team-a/"), path)
		}
	})
}

// TestIntegrationTokenRenewal: the watcher renews the 4 s token up to its
// 12 s max TTL (no login at 5 s and 7 s), then lets it go: the fetch at 14 s
// logs in again. The watcher stops once the lease left is within its grace
// (up to 20% of the TTL), so it may let the token go from about 8.4 s on.
func TestIntegrationTokenRenewal(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		want := rand.Text()
		s.put(t, "renewal", want)
		st, a := s.login("jwt")
		p := newProvider(t, nil)
		start := time.Now()
		for _, step := range []struct {
			at     time.Duration
			logins int32
		}{{0, 1}, {5 * time.Second, 1}, {7 * time.Second, 1}, {14 * time.Second, 2}} {
			time.Sleep(time.Until(start.Add(step.at)))
			v, err := fetch(t, p, st, a, "secret/renewal#password", want)
			wantValue(t, v, err, want)
			require.Equal(t, step.logins, a.n.Load(), "logins at %s", step.at)
		}
	})
}

func TestIntegrationValueNotCached(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		first, second := rand.Text(), rand.Text()
		s.put(t, "cache", first)
		st, a := s.login("approle")
		p := newProvider(t, nil)
		v, err := fetch(t, p, st, a, "secret/cache#password", first, second)
		wantValue(t, v, err, first)
		s.put(t, "cache", second)
		v, err = fetch(t, p, st, a, "secret/cache#password", first, second)
		wantValue(t, v, err, second)
	})
}

// TestIntegrationStoreDown: a store that hangs or drops connections is
// unavailable within secrets.FetchTimeout; once it is back, values flow again.
func TestIntegrationStoreDown(t *testing.T) {
	eachStand(t, func(t *testing.T, s *stand) {
		want := rand.Text()
		s.put(t, "down", want)
		u, err := url.Parse(s.addr)
		require.NoError(t, err)
		px := startProxy(t, u.Host)
		st, a := s.login("approle")
		st.Address = "http://" + px.addr
		p := newProvider(t, nil)
		v, err := fetch(t, p, st, a, "secret/down#password", want)
		wantValue(t, v, err, want)

		px.set(hang)
		start := time.Now()
		_, err = fetch(t, p, st, a, "secret/down#password", want)
		require.ErrorIs(t, err, secrets.ErrUnavailable)
		require.Less(t, time.Since(start), secrets.FetchTimeout+time.Second)

		px.set(down)
		start = time.Now()
		_, err = fetch(t, p, st, a, "secret/down#password", want)
		require.ErrorIs(t, err, secrets.ErrUnavailable)
		require.ErrorIs(t, p.Ping(t.Context(), st, a), secrets.ErrUnavailable)
		require.Less(t, time.Since(start), secrets.FetchTimeout)

		px.set(forward)
		v, err = fetch(t, p, st, a, "secret/down#password", want)
		wantValue(t, v, err, want)
		require.NoError(t, p.Ping(t.Context(), st, a))
	})
}

// proxy modes: new connections are forwarded to the stand, held without an
// answer, or closed at once.
const (
	forward = iota
	hang
	down
)

// tcpProxy forwards a local port to the stand; set drops every open
// connection and switches the mode for new ones.
type tcpProxy struct {
	to, addr string
	mu       sync.Mutex
	mode     int
	conns    []net.Conn
}

func startProxy(t *testing.T, to string) *tcpProxy {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &tcpProxy{to: to, addr: ln.Addr().String()}
	t.Cleanup(func() { _ = ln.Close(); p.set(down) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.serve(c)
		}
	}()
	return p
}

func (p *tcpProxy) serve(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.mode {
	case down:
		_ = c.Close()
		return
	case hang:
		p.conns = append(p.conns, c)
		return
	}
	up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", p.to)
	if err != nil {
		_ = c.Close()
		return
	}
	p.conns = append(p.conns, c, up)
	go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
	go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
}

func (p *tcpProxy) set(mode int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
