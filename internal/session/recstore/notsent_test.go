package recstore_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

// s3At is a store at endpoint: that of the installation, or with a transport an own bucket.
func s3At(t *testing.T, endpoint string, transport *http.Transport) *recstore.S3 {
	t.Helper()
	var hc *http.Client
	if transport != nil {
		hc = &http.Client{Transport: transport}
		t.Cleanup(hc.CloseIdleConnections)
	}
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: endpoint, Bucket: "b", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk",
	}, hc, nil)
	require.NoError(t, err)
	return s
}

// failingDial is a dialer whose every connection fails with err.
func failingDial(err error) *http.Transport {
	d := net.Dialer{Control: func(string, string, syscall.RawConn) error { return err }}
	return &http.Transport{DialContext: d.DialContext}
}

// TestS3LegalHoldNotSent: the error of a legal hold is recordings.ErrNotSent when no
// connection was made, so that no request can have left. Once a request was on its way it is
// not, whatever came back, also over HTTP/2, where another part of net/http has the
// connections. The end of ctx or of the dialer's time is never.
func TestS3LegalHoldNotSent(t *testing.T) {
	t.Setenv("AWS_NEW_RETRIES_2026", "true") // short pauses before the repetitions
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	server := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	old := httptest.NewUnstartedServer(http.NotFoundHandler())
	old.TLS = &tls.Config{MaxVersion: tls.VersionTLS12} //nolint:gosec // G402: the server that the client refuses
	old.StartTLS()
	t.Cleanup(old.Close)
	noNames := &http.Transport{DialContext: (&net.Dialer{Resolver: &net.Resolver{PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no name server") }}}).DialContext}
	cut := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	http2 := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor, "control")
		panic(http.ErrAbortHandler)
	}))
	http2.EnableHTTP2 = true
	http2.StartTLS()
	t.Cleanup(http2.Close)
	mute, err := net.Listen("tcp", "127.0.0.1:0") // nobody accepts, so no handshake ends
	require.NoError(t, err)
	t.Cleanup(func() { _ = mute.Close() })
	silent := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // or the server does not see that the client left
		<-r.Context().Done()
	}

	for name, c := range map[string]struct {
		endpoint  string
		transport *http.Transport
		code      string
		notSent   bool
	}{
		"refused, installation": {closed.URL, nil, "refused", true},
		"refused, own bucket":   {closed.URL, &http.Transport{}, "refused", true},
		"no route":              {closed.URL, failingDial(syscall.EHOSTUNREACH), "request failed", true},
		"no name":               {"http://bucket.test", noNames, "address not usable", true},
		"certificate":           {untrusted.URL, &http.Transport{}, "tls", true},
		"TLS version": {old.URL, &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13,
			InsecureSkipVerify: true}}, "tls", true}, //nolint:gosec // G402: only the version is to fail
		"no handshake in time": {"https://" + mute.Addr().String(), &http.Transport{TLSHandshakeTimeout: 50 * time.Millisecond}, "timeout", true},

		"no connection in time":  {closed.URL, failingDial(context.DeadlineExceeded), "timeout", false},
		"cut after the request":  {server(cut), nil, "request failed", false},
		"cut, own bucket":        {server(cut), &http.Transport{}, "request failed", false},
		"cut, HTTP/2":            {http2.URL, http2.Client().Transport.(*http.Transport), "request failed", false},
		"no answer to a request": {server(silent), nil, "timeout", false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, on := range []bool{true, false} {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				err := s3At(t, c.endpoint, c.transport).LegalHold(ctx, recordings.Object{Key: "k", Version: "1"}, on)
				cancel()
				require.EqualError(t, err, "recstore: legal hold k: "+c.code, "on=%t", on)
				assert.Equal(t, c.notSent, errors.Is(err, recordings.ErrNotSent), "on=%t", on)
				assert.NotErrorIs(t, err, recordings.ErrSentOnce)
			}
		})
	}
}

// TestS3LegalHoldSentThenRefused: the storage stops while it works on a request, and each
// repetition is refused. The first one can have worked.
func TestS3LegalHoldSentThenRefused(t *testing.T) {
	t.Setenv("AWS_NEW_RETRIES_2026", "true")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		_ = srv.Listener.Close()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	err := s3At(t, srv.URL, nil).LegalHold(t.Context(), recordings.Object{Key: "k", Version: "1"}, true)
	require.EqualError(t, err, "recstore: legal hold k: refused", "control: the last one had no connection")
	require.NotErrorIs(t, err, recordings.ErrNotSent)
}
