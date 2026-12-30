package relay

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A replica that finishes its handshake just after this one began to shut down
// does not hold the stop until its limit of 5s.
func TestStopLateHandshake(t *testing.T) {
	pool, _ := dbtest.New(t)
	ca := newCA(t)
	r := newRelay(t, pool, ca)
	stop := start(t, r)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca.RootPEM()))
	conf := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", GetClientCertificate: r.clientCert,
		NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13}
	c, err := net.Dial("tcp", r.cfg.InternalAddr)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	// Accepted after c: without it the listener's close may reset c.
	next, err := tls.Dial("tcp", r.cfg.InternalAddr, conf)
	require.NoError(t, err)
	require.NoError(t, next.Close())

	took := make(chan time.Duration, 1)
	go func() {
		begin := time.Now()
		_ = stop()
		took <- time.Since(begin)
	}()
	require.Eventually(t, func() bool {
		probe, err := net.Dial("tcp", r.cfg.InternalAddr)
		if err == nil {
			_ = probe.Close()
		}
		return err != nil
	}, 2*time.Second, 10*time.Millisecond, "the listener closed")
	_, err = io.WriteString(tls.Client(c, conf), "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00") // the preface and empty SETTINGS
	require.NoError(t, err)
	assert.Less(t, <-took, 4*time.Second)
}
