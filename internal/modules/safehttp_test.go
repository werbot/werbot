package modules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/sdk"
)

// TestHostSafeHTTPAllow: Host.SafeHTTP dials the private addresses of the
// operator's list (Config.SafeHTTPAllow) and still refuses the others.
func TestHostSafeHTTPAllow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)
	var host sdk.Host
	keep := func(_ context.Context, h sdk.Host) error { host = h; return nil }
	allow := safehttp.Allow{Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	newTestHost(t, Config{SafeHTTPAllow: allow}, grants{}, sdk.Module{Name: "a", Init: keep})
	require.NotNil(t, host)
	get := func(url string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		res, err := host.SafeHTTP().Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	require.NoError(t, get(srv.URL), "a listed network is reached")
	assert.ErrorContains(t, get("http://10.0.0.1/"), "address 10.0.0.1 is not allowed")
	assert.ErrorContains(t, get("http://169.254.169.254/"), "address 169.254.169.254 is not allowed")
}
