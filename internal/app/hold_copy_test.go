package app

import (
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A gateway that met a held server on a copy of its database comes back to the
// original with the certificate it had and renews it there; neither database changed.
func TestGatewayReturnsToOriginal(t *testing.T) {
	pool, _ := dbtest.New(t)
	gw, token := enrolledAt(t, pool)
	dbtest.Seed(t, pool) // another organization with a gateway
	before := gatewayState(t, pool)
	copied, _ := dbtest.Copy(t, pool)

	held := startHeld(t, copied, nil, nil)
	requireRefuses(t, gw.at(t, held.cfg.GatewayAddr))
	requireHeld(t, tryEnroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, held.api), token))
	held.stop(t)
	assert.Equal(t, before, gatewayState(t, copied))
	assert.Equal(t, before, gatewayState(t, pool))

	api, tunnel, _ := usualServer(t, pool)
	snap, _ := openStream(t, gw.at(t, tunnel))
	assert.NotEmpty(t, snap.GetVersion())
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(lookUpUser(t, gw.renew(t, tunnel).at(t, tunnel))), "the renewed certificate")
	assert.NoError(t, tryEnroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, api), token))
}

// Why a held server renews nothing: a certificate that a copy issued lets the gateway
// into the copy and no longer into the original.
func TestRenewAtCopyLocksOutOriginal(t *testing.T) {
	pool, _ := dbtest.New(t)
	gw, _ := enrolledAt(t, pool)
	copied, _ := dbtest.Copy(t, pool)

	_, atCopy, _ := usualServer(t, copied)
	renewed := gw.renew(t, atCopy)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(lookUpUser(t, renewed.at(t, atCopy))), "the copy takes it")

	_, tunnel, _ := usualServer(t, pool)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(lookUpUser(t, renewed.at(t, tunnel))))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(lookUpUser(t, gw.at(t, tunnel))), "control: the certificate from before")
}
