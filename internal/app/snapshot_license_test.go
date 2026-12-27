package app

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/system"
)

// The license issuer of this package's tests: kid "test".
var (
	testLicensePub, testLicenseKey, _ = ed25519.GenerateKey(nil)
	testLicenseKeys                   = map[string]ed25519.PublicKey{"test": testLicensePub}
)

func TestSnapshotLicense(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, _ := s.org(t, "owner")
	now := time.Now()
	s.d.Licenses = system.NewLicenses(system.LicenseConfig{Pool: s.pool, Keys: testLicenseKeys, Now: func() time.Time { return now }})
	withLicenseHost(t, s)
	snaps := tunnelSnapshots{s: s.d, logger: slog.New(slog.DiscardHandler)}
	snapshot := func() *gatewayv1.Snapshot {
		require.NoError(t, s.d.Licenses.Load(ctx))
		out, err := snaps.Org(ctx, org)
		require.NoError(t, err)
		return out
	}

	none := snapshot()
	assert.Empty(t, none.GetLicense().GetGrants(), "no license, no grants")
	storeLicense(t, s.pool, []string{"saml"}, now.AddDate(1, 0, 0))
	valid := snapshot()
	assert.True(t, proto.Equal(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{"saml": {Enforce: true, Configure: true}}},
		valid.GetLicense()), "valid: %v", valid.GetLicense())
	now = now.AddDate(1, 0, 15) // after the grace period
	expired := snapshot()
	assert.True(t, proto.Equal(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{"saml": {Enforce: true}}},
		expired.GetLicense()), "expired: %v", expired.GetLicense())

	encoded := [][]byte{marshalSnapshot(t, none), marshalSnapshot(t, valid), marshalSnapshot(t, expired)}
	assert.NotEqual(t, encoded[0], encoded[1])
	assert.NotEqual(t, encoded[1], encoded[2])
	assert.NotEqual(t, encoded[0], encoded[2])
}

// licenseFor is a license of features for the installation of pool, issued
// by testLicenseKey a year before expiresAt.
func licenseFor(t *testing.T, pool *pgxpool.Pool, features []string, expiresAt time.Time) license.Payload {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	var aud string
	require.NoError(t, sys.QueryRow(context.Background(), "SELECT id::text FROM installation").Scan(&aud))
	return license.Payload{V: 1, ID: "lic-" + uuid.NewString()[:8], KID: "test", Customer: "Acme", Aud: aud,
		IssuedAt: expiresAt.AddDate(-1, 0, 0), ExpiresAt: expiresAt, Features: features}
}

// signLicense is the token of licenseFor, for LicenseService.SetLicense.
func signLicense(t *testing.T, pool *pgxpool.Pool, features []string, expiresAt time.Time) string {
	t.Helper()
	token, err := license.Sign(licenseFor(t, pool, features, expiresAt), testLicenseKey)
	require.NoError(t, err)
	return token
}

// storeLicense replaces the stored license with licenseFor, expired or not,
// recorded as uploaded while valid (license.check records its later states),
// and notifies the replicas.
func storeLicense(t *testing.T, pool *pgxpool.Pool, features []string, expiresAt time.Time) {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	p := licenseFor(t, pool, features, expiresAt)
	payload, err := json.Marshal(p)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM license"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO license (id, payload, signature, kid, state) VALUES ($1, $2, $3, 'test', 'valid')",
			p.ID, payload, ed25519.Sign(testLicenseKey, payload)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "SELECT pg_notify('werbot_license_changed', '')")
		return err
	}))
}

// startLicensed runs `werbot-server server <args>` on dbURL trusting
// testLicenseKey and waits for /healthz.
func startLicensed(t *testing.T, dbURL string, args ...string) replica {
	t.Helper()
	return startWithOptions(t, dbURL, Options{LicenseKeys: testLicenseKeys}, args...)
}

// startReplicaOf is startLicensed for one more server on the database of the one at
// base: the replicas of an installation have one public address.
func startReplicaOf(t *testing.T, dbURL, base string) replica {
	t.Helper()
	return startAt(t, dbURL, base, Options{LicenseKeys: testLicenseKeys})
}

// startWithOptions is startLicensed with RunWithOptions.
func startWithOptions(t *testing.T, dbURL string, o Options, args ...string) replica {
	t.Helper()
	return startAt(t, dbURL, "", o, args...)
}

// startAt is startWithOptions under the address publicURL, "" for the one it listens on,
// which its browsers use in both cases.
func startAt(t *testing.T, dbURL, publicURL string, o Options, args ...string) replica {
	t.Helper()
	httpAddr := freeAddr(t)
	getenv := env(map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": cmp.Or(publicURL, "http://"+httpAddr), "WERBOT_WEB_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development", "WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0",
	})
	return startRunWith(t, append([]string{"server"}, args...), getenv, o).healthy(t)
}

// ownerOf sets up the owner of the fresh server at base and returns the
// owner's cookie client.
func ownerOf(t *testing.T, base string) *http.Client {
	t.Helper()
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, base).Setup(context.Background(), connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	return hc
}

// leaderLocks counts the granted advisory locks of the leader compat/main.
func leaderLocks(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	var n int
	require.NoError(t, sys.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1 AND granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended('werbot_leader:' || $1, 0)`, compatLeaderKey).Scan(&n))
	return n
}

// queuePaused reports whether the queue ee_compat exists and is paused.
func queuePaused(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	var paused bool
	require.NoError(t, sys.QueryRow(context.Background(),
		"SELECT coalesce(bool_and(paused_at IS NOT NULL), false) FROM river_queue WHERE name = 'ee_compat'").Scan(&paused))
	return paused
}
