package safehttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpecialAddr(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:100.64.0.1", "::ffff:192.0.2.1", "fe80::1", "fe80::1%en0", "fc00::1", "192.0.2.1", "0.0.0.0", "0.1.2.3",
		"::", "224.0.0.1", "ff02::1", "ff01::1", "192.0.0.8", "198.18.0.1", "198.51.100.7", "203.0.113.9",
		"240.0.0.1", "255.255.255.255", "64:ff9b::1.2.3.4", "64:ff9b:1::1", "100::1", "2001::1", "2001:db8::1", "2002::1",
	} {
		assert.True(t, SpecialAddr(netip.MustParseAddr(s)), s)
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700::1111", "::ffff:1.1.1.1", "11.0.0.1", "2001:4860::8888"} {
		assert.False(t, SpecialAddr(netip.MustParseAddr(s)), s)
	}
	assert.True(t, SpecialAddr(netip.Addr{}), "an invalid address is refused")
}

// TestRefuseChecksDialedAddress: the dial-time check takes the address the
// dialer is about to connect to, after DNS, and passes public ones.
func TestRefuseChecksDialedAddress(t *testing.T) {
	require.NoError(t, refuse("tcp4", "1.1.1.1:443", nil))
	require.NoError(t, refuse("tcp6", "[2606:4700::1111]:443", nil))
	require.EqualError(t, refuse("tcp4", "169.254.169.254:80", nil), "address 169.254.169.254 is not allowed")
	require.EqualError(t, refuse("tcp6", "[::ffff:127.0.0.1]:80", nil), "address 127.0.0.1 is not allowed")
	require.Error(t, refuse("tcp", "not-an-address", nil))
}

// TestClientRefusesSpecialIPs: a loopback server is never reached.
func TestClientRefusesSpecialIPs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	res, err := NewClient(5 * time.Second).Get(srv.URL + "/c.json")
	if res != nil {
		_ = res.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "address 127.0.0.1 is not allowed")
	assert.Zero(t, hits.Load(), "the server was reached")
}

// TestClientRefusesResolvedName: a name is checked at the address it
// resolves to (localhost: 127.0.0.1 or ::1), not by its spelling.
func TestClientRefusesResolvedName(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	res, err := NewClient(5 * time.Second).Get("https://localhost:" + port + "/c.json")
	if res != nil {
		_ = res.Body.Close()
	}
	require.Error(t, err)
	assert.Regexp(t, `address (127\.0\.0\.1|::1) is not allowed`, err.Error())
	assert.Zero(t, hits.Load(), "the server was reached")
}

// TestClientNoRedirects: a 302 is returned to the caller as is and its
// Location is never requested.
func TestClientNoRedirects(t *testing.T) {
	var second atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { second.Add(1) }))
	defer target.Close()
	first := httptest.NewServer(http.RedirectHandler(target.URL+"/next", http.StatusFound))
	defer first.Close()

	c := NewClient(5 * time.Second)
	c.Transport = http.DefaultTransport // loopback test servers; the redirect rule is the client's own
	res, err := c.Get(first.URL)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusFound, res.StatusCode)
	assert.Zero(t, second.Load(), "the redirect was followed")
}

// TestClientIgnoresProxyEnv: the dial goes to the target, never to a proxy
// from the environment (whose address the check would see instead).
func TestClientIgnoresProxyEnv(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("NO_PROXY", "")
	c := NewClient(5 * time.Second)
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy)
	res, err := c.Get("http://192.0.2.1/c.json")
	if res != nil {
		_ = res.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "address 192.0.2.1 is not allowed")
	assert.False(t, strings.Contains(err.Error(), "127.0.0.1"), "dialed the proxy")
}

func TestClientSettings(t *testing.T) {
	c := NewClient(3 * time.Second)
	assert.Equal(t, 3*time.Second, c.Timeout)
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, tr.TLSClientConfig)
	assert.EqualValues(t, 0x0303, tr.TLSClientConfig.MinVersion, "TLS 1.2 at least")
}

// TestStreamClientBlocksPrivateAddresses: the stream client refuses the same
// addresses as NewClient, follows no redirect and uses no proxy.
func TestStreamClientBlocksPrivateAddresses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := NewStreamClient(5 * time.Second)
	res, err := c.Get(srv.URL)
	if res != nil {
		_ = res.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "address 127.0.0.1 is not allowed")
	require.ErrorIs(t, err, ErrAddressNotAllowed)
	assert.Zero(t, hits.Load(), "the server was reached")
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy)
	assert.EqualValues(t, 0x0303, tr.TLSClientConfig.MinVersion)
	assert.Equal(t, http.ErrUseLastResponse, c.CheckRedirect(nil, nil))
}

// TestStreamClientNoTotalTimeout: the body may take longer than connect, the
// response headers may not.
func TestStreamClientNoTotalTimeout(t *testing.T) {
	const connect = 200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/silent" {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * connect):
			}
			return
		}
		w.(http.Flusher).Flush()
		time.Sleep(3 * connect)
		_, _ = w.Write([]byte("late"))
	}))
	defer srv.Close()
	c := NewStreamClient(connect)
	assert.Zero(t, c.Timeout)
	tr := c.Transport.(*http.Transport)
	assert.Equal(t, connect, tr.TLSHandshakeTimeout)
	assert.Equal(t, 90*time.Second, tr.IdleConnTimeout)
	tr.DialContext = (&net.Dialer{}).DialContext // loopback test server; the dial rule has its own test
	res, err := c.Get(srv.URL + "/slow")
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "late", string(body))

	res, err = c.Get(srv.URL + "/silent")
	if res != nil {
		_ = res.Body.Close()
	}
	require.ErrorContains(t, err, "timeout awaiting response headers")
}

// TestClientHeaderLimit: headers without an end cost 64 KiB, not the 10 MiB that
// net/http reads by default, with every client and with both versions of HTTP.
func TestClientHeaderLimit(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		w.Header().Set("X-Filler", strings.Repeat("a", size))
	})
	for _, proto := range []int{1, 2} {
		srv := httptest.NewUnstartedServer(h)
		srv.EnableHTTP2 = proto == 2
		srv.StartTLS()
		t.Cleanup(srv.Close)
		for name, c := range map[string]*http.Client{
			"NewClient": NewClient(5 * time.Second), "NewAllowClient": NewAllowClient(5*time.Second, Allow{}), "NewStreamClient": NewStreamClient(5 * time.Second),
		} {
			t.Run(name+"/"+strconv.Itoa(proto), func(t *testing.T) {
				tr := c.Transport.(*http.Transport)
				tr.DialContext = (&net.Dialer{}).DialContext // loopback test server
				tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
				res, err := c.Get(srv.URL + "?size=" + strconv.Itoa(60<<10))
				require.NoError(t, err)
				_ = res.Body.Close()
				assert.Equal(t, proto, res.ProtoMajor)
				res, err = c.Get(srv.URL + "?size=" + strconv.Itoa(65<<10))
				if res != nil {
					_ = res.Body.Close()
				}
				require.Error(t, err)
				assert.Regexp(t, "exceeded 65536 bytes|larger than advertised limit|COMPRESSION_ERROR", err.Error())
			})
		}
	}
}

// TestStreamClientKeepsConnections: requests at the same time leave their
// connections to the next ones, so that not every one of them needs a handshake.
func TestStreamClientKeepsConnections(t *testing.T) {
	const atOnce = 8
	var waiting sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		waiting.Done()
		waiting.Wait()
	}))
	defer srv.Close()
	c := NewStreamClient(5 * time.Second)
	var dials atomic.Int32
	c.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr) // loopback test server
	}
	for range 3 {
		waiting.Add(atOnce)
		var asked sync.WaitGroup
		for range atOnce {
			asked.Go(func() {
				res, err := c.Get(srv.URL)
				if assert.NoError(t, err) {
					_ = res.Body.Close()
				}
			})
		}
		asked.Wait()
	}
	assert.EqualValues(t, atOnce, dials.Load())
}
