package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/tunnel"
)

// tunnelSecret keeps the login name of the admin slot.
func TestTunnelSecretUsername(t *testing.T) {
	got := tunnelSecret(credential.Secret{Kind: connector.CredentialPassword, Ref: "vault://main/kv/db#pw", Username: "wb_admin", Version: 7})
	assert.Equal(t, tunnel.Secret{Kind: "password", Ref: "vault://main/kv/db#pw", Username: "wb_admin"}, got)
}
