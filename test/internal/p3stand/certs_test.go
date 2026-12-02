package p3stand

import (
	"crypto/tls"
	"crypto/x509"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteCerts: ca.pem verifies <name>.pem for its DNS name only, each key
// matches its certificate, keys are 0600 and certificates 0644, and
// ServerTLS serves a name the CA vouches for.
func TestWriteCerts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	require.NoError(t, WriteCerts(dir, "a.werbot.test", "b"))
	ca, err := CAPEM(dir)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(ca)))
	requireMode(t, filepath.Join(dir, "ca.pem"), 0o644)
	for _, name := range []string{"a.werbot.test", "b"} {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, name+".pem"), filepath.Join(dir, name+"-key.pem"))
		require.NoError(t, err, "the key of %s matches its certificate", name)
		_, err = pair.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots})
		require.NoError(t, err, "ca.pem verifies %s", name)
		_, err = pair.Leaf.Verify(x509.VerifyOptions{DNSName: "other.werbot.test", Roots: roots})
		require.Error(t, err, "the certificate of %s is refused for another name", name)
		assert.LessOrEqual(t, pair.Leaf.NotAfter.Sub(pair.Leaf.NotBefore), certTTL+time.Minute)
		requireMode(t, filepath.Join(dir, name+".pem"), 0o644)
		requireMode(t, filepath.Join(dir, name+"-key.pem"), 0o600)
	}

	cfg, err := ServerTLS(dir, "a.werbot.test")
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "a.werbot.test", MinVersion: tls.VersionTLS13}}}
	res, err := client.Get(srv.URL) //nolint:noctx // test client
	require.NoError(t, err, "a client that trusts only ca.pem accepts the served name")
	_ = res.Body.Close()
}

func requireMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want, fi.Mode().Perm(), path)
}
