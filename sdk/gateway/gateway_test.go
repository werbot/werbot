package gateway_test

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk/gateway"
)

// A Secret logs as [redacted], alone or inside a Session.
func TestSecretRedacted(t *testing.T) {
	const marker = "pw-marker-sdk-gateway"
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	s := gateway.Session{Secret: gateway.Secret{Kind: "password", Value: []byte(marker), Username: "wb-alice"}}
	log.Info("issued", "secret", s.Secret)
	log.Info("issued", "session", s)
	assert.Contains(t, buf.String(), "secret=[redacted]")
	assert.NotContains(t, buf.String(), marker)
}
