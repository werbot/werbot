package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// appSecrets are the tables with the secrets of applications.
var appSecrets = []string{"gateway_tls_cert", "oidc_app_client", "saml_idp_key"}

// TestAppsAroundReseal: a sign-in to an OIDC application, one to a console over
// SAML and a TLS handshake with a gateway that starts work while the secrets of
// the applications are under the installation key and after they moved to the
// key of the organization, on a server that runs all the time.
func TestAppsAroundReseal(t *testing.T) {
	a := startApps(t)
	ctx, org := t.Context(), a.orgID(t)
	app := a.startOIDCApp(t)
	alice := app.around(t, "alice")
	sp := startSP(t, gcpEntity)
	consoleID := a.addConsoleOf(t, sp)
	info := a.idpInfo(t)
	next, err := a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{}))
	require.NoError(t, err)
	sp.learn(t, info.GetMetadataUrl())
	require.Len(t, sp.certs, 2)

	signIns := func(when string, cert int) {
		t.Helper()
		assert.Empty(t, app.signIn(t, alice).refused, when)
		got := signInTo(t, a.apps, sp, &werbotv1.OpenConsoleRequest{ResourceId: consoleID.String()})
		assert.True(t, got.cert.Equal(sp.certs[cert]), "%s: signed by certificate %d", when, cert)
		a.runFront(t, a.newJoinToken(t))
		a.handshake(t, when)
	}

	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil) // testSecretKey
	require.NoError(t, err)
	keys, err := orgkey.New(ctx, a.pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	require.NoError(t, dbx.System(ctx, a.sys, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		cols, err := orglife.SealedColumns(ctx, tx)
		for _, c := range cols {
			for _, table := range appSecrets {
				if c.Table == table {
					underInstallation(t, tx, c, keys, box, org)
				}
			}
		}
		return err
	}))
	installation := []string{box.KeyID(), box.KeyID(), box.KeyID(), box.KeyID()}
	require.Equal(t, installation, a.appKeyIDs(t))
	signIns("under the installation key", 0)
	require.Equal(t, installation, a.appKeyIDs(t), "nothing moved them meanwhile")

	res, err := orglife.Reseal(ctx, a.pool, keys, org)
	require.NoError(t, err)
	assert.Empty(t, res.Unmoved)
	for _, id := range a.appKeyIDs(t) {
		require.True(t, strings.HasPrefix(id, "org:"), id)
	}
	signIns("under the key of the organization", 0)
	_, err = a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{Promote: true, NextCertPem: next.Msg.GetNextCertPem()}))
	require.NoError(t, err)
	signIns("the next SAML key, moved while it waited", 1)
}

// appKeyIDs are the key ids of the secrets of applications: of the certificate, the
// client, the SAML key and the next one.
func (a *appsStack) appKeyIDs(t *testing.T) (ids []string) {
	t.Helper()
	require.NoError(t, a.sys.QueryRow(t.Context(), `SELECT ARRAY[(SELECT key_id FROM gateway_tls_cert), (SELECT key_id FROM oidc_app_client),
		(SELECT key_id FROM saml_idp_key), (SELECT next_key_id FROM saml_idp_key)]`).Scan(&ids))
	return ids
}

// handshake waits until the last front has the certificate of the apps domain.
func (a *appsStack) handshake(t *testing.T, when string) {
	t.Helper()
	front := a.fronts[len(a.fronts)-1]
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		d := tls.Dialer{NetDialer: &net.Dialer{}, Config: &tls.Config{ServerName: "grafana." + e2eAppsDomain, RootCAs: a.roots, MinVersion: tls.VersionTLS12}}
		conn, err := d.DialContext(ctx, "tcp", front)
		if assert.NoError(c, err) {
			_ = conn.Close()
		}
	}, 15*time.Second, 50*time.Millisecond, when)
}
