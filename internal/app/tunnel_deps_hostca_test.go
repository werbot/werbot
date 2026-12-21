package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/session"
)

// enrollHost enrolls a new host key into p's organization with a new join token.
func (s stage4) enrollHost(ctx context.Context, t *testing.T, p principal.Principal) inventory.HostEnrollment {
	t.Helper()
	_, token, err := s.d.Hosts.CreateJoinToken(ctx, p, "web", nil, 0, 0)
	require.NoError(t, err)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	principals := []string{"10.0.0.5"}
	sig, err := key.Sign(rand.Reader, sshca.EnrollPayload(token, "web-1", principals, key.PublicKey()))
	require.NoError(t, err)
	e, err := s.d.Hosts.Enroll(ctx, inventory.EnrollInput{Token: token, Hostname: "web-1", Principals: principals,
		HostKey: key.PublicKey(), Signature: gossh.Marshal(sig), IP: netip.MustParseAddr("192.0.2.1")})
	require.NoError(t, err)
	return e
}

// The organization part carries the host CA keys and the revoked host
// serials. Building never creates the host CA; enrolling does; a rotation
// adds the next key; a revoked host's serial follows. Each step changes the
// snapshot, so the gateways get it.
func TestSnapshotHostCA(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	p := principal.Principal{UserID: owner, OrgID: org, Role: "owner"}
	b := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots
	var last []byte
	build := func(what string) *gatewayv1.Snapshot {
		t.Helper()
		snap, err := b.Org(context.Background(), org)
		require.NoError(t, err)
		enc := marshalSnapshot(t, snap)
		require.False(t, bytes.Equal(enc, last), "%s: the snapshot did not change", what)
		last = enc
		return snap
	}

	snap := build("first")
	assert.Empty(t, snap.GetHostCaKeys())
	assert.Empty(t, snap.GetRevokedHostSerials())
	var n int
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT count(*) FROM org_ca WHERE org_id = $1 AND purpose IN ('target', 'host')", org).Scan(&n))
	assert.Zero(t, n, "a snapshot build creates no CA")

	host := s.enrollHost(ctx, t, p)
	_, hostKeys, err := s.d.Identity.CAKeys(ctx, org)
	require.NoError(t, err)
	require.Len(t, hostKeys, 1)
	snap = build("enrolled")
	assert.Equal(t, hostKeys, snap.GetHostCaKeys())

	_, err = s.d.Identity.StartRotation(ctx, p, identity.CAPurposeHost, "")
	require.NoError(t, err)
	snap = build("rotating")
	require.Len(t, snap.GetHostCaKeys(), 2)
	assert.Equal(t, hostKeys[0], snap.GetHostCaKeys()[0], "current key first, then the next one")

	require.NoError(t, s.d.Hosts.Revoke(ctx, p, host.HostID))
	snap = build("revoked")
	assert.Equal(t, []uint64{host.Certificate.Serial}, snap.GetRevokedHostSerials())
}

// The deny-all snapshot of a policy that does not compile still carries the
// host CA keys and the revoked serials: host certificates keep their checks.
func TestSnapshotHostCADenyAll(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	p := principal.Principal{UserID: owner, OrgID: org, Role: "owner"}
	gw, _ := s.gatewayPool(ctx, t, owner)
	host := s.enrollHost(ctx, t, p)
	require.NoError(t, s.d.Hosts.Revoke(ctx, p, host.HostID))
	_, err := dbtest.OwnerPool(t, s.pool).Exec(ctx, `ALTER TABLE access_binding DROP CONSTRAINT access_binding_subject_type_check`)
	require.NoError(t, err)
	_, err = s.sys.Exec(ctx, `UPDATE access_binding SET subject_type = 'robot' WHERE org_id = $1`, org)
	require.NoError(t, err)

	snap, err := buildSnapshot(context.Background(), newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots, org, gw)
	require.NoError(t, err)
	assert.Empty(t, snap.GetCedarPolicies())
	assert.Len(t, snap.GetHostCaKeys(), 1)
	assert.Equal(t, []uint64{host.Certificate.Serial}, snap.GetRevokedHostSerials())
}

// The tunnel signs target certificates through identity.
func TestTunnelDepsTargetCerts(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	d := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	assert.Same(t, s.d.Identity, d.TargetCerts)
}

// The gateway reports the capability the server's session start asks for.
func TestHostCertCapabilityMatches(t *testing.T) {
	assert.Equal(t, session.HostCertCapability, gateway.HostCertCapability)
}

// The gateway reports the capability a waiting start asks for.
func TestRecheckCapabilityMatches(t *testing.T) {
	assert.Equal(t, session.RecheckCapability, gateway.RecheckCapability)
}

// The gateway reports the capability the server's relay tickets ask for.
func TestRelayCapabilityMatches(t *testing.T) {
	assert.Equal(t, session.RelayCapability, gateway.RelayCapability)
}
