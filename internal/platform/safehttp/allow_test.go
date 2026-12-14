package safehttp

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSafeHTTPAllow: the operator's list lets module clients dial the
// private addresses it names, and nothing else changes: an empty list is
// NewClient, a listed host lifts the check only for dials to that host,
// link-local, unspecified and multicast addresses stay refused even when
// listed, and NewClient (the CIMD and MCP upstream client) ignores the list.
func TestSafeHTTPAllow(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	get := func(t *testing.T, c *http.Client, url string) error {
		t.Helper()
		res, err := c.Get(url)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	loopback := Allow{Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}

	t.Run("listed network", func(t *testing.T) {
		before := hits.Load()
		require.NoError(t, get(t, NewAllowClient(5*time.Second, loopback), srv.URL), "positive control: a listed network is reached")
		assert.Equal(t, before+1, hits.Load())
		other := Allow{Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
		assert.ErrorContains(t, get(t, NewAllowClient(5*time.Second, other), srv.URL), "address 127.0.0.1 is not allowed")
		assert.Equal(t, before+1, hits.Load(), "an address outside the list was reached")
	})

	t.Run("empty list", func(t *testing.T) {
		before := hits.Load()
		assert.ErrorContains(t, get(t, NewAllowClient(5*time.Second, Allow{}), srv.URL), "address 127.0.0.1 is not allowed")
		assert.Equal(t, before, hits.Load())
	})

	t.Run("listed host", func(t *testing.T) {
		before := hits.Load()
		host := NewAllowClient(5*time.Second, Allow{Hosts: []string{"LocalHost"}})
		require.NoError(t, get(t, host, "http://localhost:"+port+"/"), "positive control: a dial to the listed host is reached")
		assert.Equal(t, before+1, hits.Load())
		assert.ErrorContains(t, get(t, host, srv.URL), "address 127.0.0.1 is not allowed", "another host name of the same address")
		assert.Equal(t, before+1, hits.Load())
	})

	t.Run("NewClient ignores the list", func(t *testing.T) {
		before := hits.Load()
		assert.ErrorContains(t, get(t, NewClient(5*time.Second), srv.URL), "address 127.0.0.1 is not allowed")
		assert.Equal(t, before, hits.Load())
	})

	t.Run("metadata under a covering network", func(t *testing.T) {
		covering := Allow{Prefixes: []netip.Prefix{netip.MustParsePrefix("fd00::/8"), netip.MustParsePrefix("100.64.0.0/10")}}
		listed := refuseUnless(covering.listed)
		require.NoError(t, listed("tcp", "[fd00::1]:80", nil), "positive control: another address of the network passes")
		require.NoError(t, listed("tcp", "100.100.100.1:80", nil), "positive control: another address of the network passes")
		assert.ErrorContains(t, listed("tcp", "[fd00:ec2::254]:80", nil), "address fd00:ec2::254 is not allowed")
		assert.ErrorContains(t, listed("tcp", "100.100.100.200:80", nil), "address 100.100.100.200 is not allowed")
	})

	t.Run("never listable", func(t *testing.T) {
		all := Allow{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}}
		listed, lifted := refuseUnless(all.listed), refuseUnless(listable)
		for _, ok := range []string{"10.1.2.3:443", "127.0.0.1:443", "[fd00::1]:443", "[fd00:ec2::253]:443", "100.100.100.1:443", "[::1]:443", "1.1.1.1:443"} {
			require.NoError(t, listed("tcp", ok, nil), "positive control: %s is listed", ok)
			require.NoError(t, lifted("tcp", ok, nil), "positive control: %s passes a listed host", ok)
		}
		for _, never := range []string{"169.254.169.254:80", "[fe80::1]:80", "[fe80::1%en0]:80", "[::ffff:169.254.169.254]:80",
			"0.0.0.0:80", "[::]:80", "224.0.0.1:80", "[ff02::1]:80", "[ff01::1]:80",
			"[fd00:ec2::254]:80", "100.100.100.200:80", "[::ffff:100.100.100.200]:80"} {
			assert.ErrorContains(t, listed("tcp", never, nil), "is not allowed", never)
			assert.ErrorContains(t, lifted("tcp", never, nil), "is not allowed", never)
		}
	})
}
