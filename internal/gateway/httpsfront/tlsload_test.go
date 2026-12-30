package httpsfront

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTLSRefreshDeadline: a refresh that the server does not answer ends at
// the front's own deadline; the handshake that ran it gets the previous
// certificate.
func TestTLSRefreshDeadline(t *testing.T) {
	e := newEnv(t, nil)
	_, err := e.handshake(t)
	require.NoError(t, err, "positive control: the loaded certificate")

	e.ctl.set(func(c *fakeControl) { c.tlsBlock = true })
	e.clock.add(CertRefresh)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, err := e.dialer().DialContext(ctx, "tcp", e.addr)
	require.NoError(t, err, "the handshake does not wait for the server")
	_ = c.Close()
}

// TestTLSRetryAfterFailure: after a failed load the next one runs within
// CertRetry, not a whole CertRefresh later.
func TestTLSRetryAfterFailure(t *testing.T) {
	e := newEnv(t, nil)
	e.ctl.setState(TLSState{}, errors.New("server unreachable"))
	e.clock.add(CertRefresh)
	cs, err := e.handshake(t)
	require.NoError(t, err)
	require.EqualValues(t, 2, cs.PeerCertificates[0].SerialNumber.Int64(), "the failed load keeps the previous certificate")

	e.ctl.setState(e.ca.state(t, 3, time.Now().Add(time.Hour)), nil)
	e.clock.add(CertRetry)
	cs, err = e.handshake(t)
	require.NoError(t, err)
	assert.EqualValues(t, 3, cs.PeerCertificates[0].SerialNumber.Int64())
}

// TestTLSLoadLoggedOncePerChange: a load that keeps failing the same way is
// logged once; a recovery and a new failure are logged once each.
func TestTLSLoadLoggedOncePerChange(t *testing.T) {
	logs := &syncBuffer{}
	e := newEnv(t, slog.New(slog.NewTextHandler(logs, nil)))
	good := e.ctl.state
	e.ctl.setState(TLSState{}, errors.New("apps: the server does not serve the apps certificate"))
	for range 3 {
		e.clock.add(CertRefresh)
		_, err := e.handshake(t)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "not loaded"))

	e.ctl.setState(good, nil)
	e.clock.add(CertRefresh)
	_, err := e.handshake(t)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "certificate loaded"))

	e.ctl.setState(TLSState{}, errors.New("apps: the server does not serve the apps certificate"))
	e.clock.add(CertRefresh)
	_, err = e.handshake(t)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(logs.String(), "not loaded"))
}
