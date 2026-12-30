package siteconnector

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// A panic while a request is served over a stream is an error in the log of the gateway,
// without the credential that the code at fault had in its hands.
func TestStreamPanicLogged(t *testing.T) {
	var log lockedBuf
	e := newEnv(t, func(c *sitev1.Config) { c.Preset = "digitalocean" }, nil)
	e.s.Log = slog.New(slog.NewTextHandler(&log, nil))
	near, far := net.Pipe()
	e.s.Stream = near
	ask := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision {
		return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
	}}
	ctx := gateway.WithHooks(t.Context(), gateway.SessionHooks{PDP: ask, Approve: func(context.Context, gateway.ApprovalInput, func(id, url string, timeout time.Duration) error) error {
		panic("no approval with " + marker)
	}})
	served := make(chan error, 1)
	go func() { served <- New().Serve(ctx, e.s) }()

	require.NoError(t, far.SetDeadline(time.Now().Add(10*time.Second)))
	_, err := io.WriteString(far, "DELETE /v2/droplets/1 HTTP/1.1\r\nHost: app\r\n\r\n")
	require.NoError(t, err)
	_, err = http.ReadResponse(bufio.NewReader(far), nil) //nolint:bodyclose // there is none
	require.Error(t, err, "the panic closes the connection")
	require.NoError(t, <-served)
	assert.Empty(t, e.requests())

	assert.Contains(t, log.String(), "level=ERROR")
	assert.Contains(t, log.String(), "no approval with [redacted]")
	assert.NotContains(t, log.String(), marker)
}
