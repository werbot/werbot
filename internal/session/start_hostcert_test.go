package session

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// A session on an ssh resource that requires host certificates starts only on
// an instance whose last reported connectors carry HostCertCapability: an
// older gateway would not check the certificate (Ruling T12-a). Resources
// without the flag, and other types, start on any instance.
func TestStartRequiresHostCertCapability(t *testing.T) {
	e := setup(t)
	cfg, err := protojson.Marshal(&sshv1.Config{Host: "10.0.0.5", Port: 22, Login: "root", HostCertRequired: true})
	require.NoError(t, err)
	start := func() error {
		_, err := e.svc.Start(bg, Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
			ClientIP: netip.MustParseAddr("10.0.0.1")})
		return err
	}
	sessions := func() (n int) {
		require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*) FROM session").Scan(&n))
		return n
	}

	e.exec(t, "UPDATE gateway_instance SET connectors = '{ssh}' WHERE id = $1", e.a)
	require.NoError(t, start(), "no host_cert_required: any instance")

	e.exec(t, "UPDATE resource SET config = $1 WHERE id = $2", cfg, e.res)
	err = start()
	require.ErrorIs(t, err, ErrHostCertUnsupported)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Contains(t, err.Error(), "gateway does not support host certificates; upgrade it")
	e.exec(t, `UPDATE resource SET config = '{"host_cert_required": true}' WHERE id = $1`, e.res)
	require.ErrorIs(t, start(), ErrHostCertUnsupported, "the proto field name counts too")
	assert.Equal(t, 1, sessions(), "a refused start writes no session")

	e.exec(t, "UPDATE gateway_instance SET connectors = $1 WHERE id = $2", []string{"ssh", HostCertCapability}, e.a)
	require.NoError(t, start(), "the instance reported the capability")
	e.exec(t, "UPDATE gateway_instance SET connectors = '{ssh}' WHERE id = $1", e.a)
	require.ErrorIs(t, start(), ErrHostCertUnsupported, "the last report counts")
	e.exec(t, "UPDATE gateway_instance SET connectors = $1 WHERE id = $2", []string{HostCertCapability}, e.b)
	require.ErrorIs(t, start(), ErrHostCertUnsupported, "another instance of the pool does not count")

	e.exec(t, "UPDATE resource SET type = 'rdp' WHERE id = $1", e.res)
	require.NoError(t, start(), "only ssh resources")
}
