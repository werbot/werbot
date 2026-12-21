package inventory_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/version"
)

// serverVersion makes v the version of the server for the test.
func serverVersion(t *testing.T, v string) {
	t.Helper()
	prev := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = prev })
}

// minVersion sets installation.gateway_min_version, as an operator does.
func (e gwEnv) minVersion(t *testing.T, v string) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(), "UPDATE installation SET gateway_min_version = $1", v)
	require.NoError(t, err)
}

// enrollVersion enrolls a gateway of version v with tok.
func (e gwEnv) enrollVersion(t *testing.T, tok, v string) (inventory.Enrollment, error) {
	t.Helper()
	r := enrollReq(tok, csr(t), "gw-"+v)
	r.Version = v
	return e.gw.Enroll(context.Background(), r)
}

// refused asserts the refusal of the version policy with text.
func refused(t *testing.T, err error, text string) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, text)
}

// A gateway below the minimum gets no instance and spends no use of its
// token; the same token enrolls it after an upgrade.
func TestEnrollRejectsUnsupportedVersion(t *testing.T) {
	serverVersion(t, "1.5.0")
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	tok := e.token(t, g.ID, 1)
	_, err := e.enrollVersion(t, tok, "1.3.0")
	require.NoError(t, err)
	assert.Equal(t, 1, e.uses(t, tok))

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	tok = e.token(t, g.ID, 1)
	_, err = e.enrollVersion(t, tok, "1.2.0")
	refused(t, err, "gateway version 1.2 unsupported, minimum 1.3")
	assert.Equal(t, 0, e.uses(t, tok), "a refused gateway spends no use")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_instance WHERE gateway_id = $1", g.ID))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'gateway.instance.enroll'"))
	assert.Contains(t, logs.String(), `level=WARN msg="gateway enroll rejected" version=1.2.0 hostname=gw-1.2.0`)
	assert.NotContains(t, logs.String(), tok)

	_, err = e.enrollVersion(t, tok, "1.3.0")
	require.NoError(t, err, "the token still enrolls an accepted version")

	// tok is exhausted now: an old gateway learns nothing about the policy.
	_, err = e.enrollVersion(t, tok, "1.2.0")
	require.ErrorIs(t, err, inventory.ErrInvalidJoinToken)
	assert.NotContains(t, err.Error(), "minimum")
}

// The operator's minimum replaces the server's rule in both directions, for
// Enroll and for the tunnel, at once.
func TestEnrollHonoursMinVersionOverride(t *testing.T) {
	serverVersion(t, "1.5.0")
	e := gwSetup(t)
	tok := e.token(t, e.newPool(t, "edge").ID, 10)
	check := func(v string) error {
		_, err := e.enrollVersion(t, tok, v)
		tunnel := e.gw.CheckVersion(context.Background(), e.org, v)
		assert.Equal(t, err == nil, tunnel == nil, "Enroll and CheckVersion agree on %s", v)
		return err
	}
	require.NoError(t, check("1.3.5"))
	e.minVersion(t, "1.4.0")
	refused(t, check("1.3.5"), "gateway version 1.3 unsupported, minimum 1.4")
	e.minVersion(t, "")
	require.NoError(t, check("1.3.5"))

	// Server 1.3 refuses the 1.0 gateways; the operator can let them in.
	serverVersion(t, "1.3.0")
	require.NoError(t, check("1.1.1"))
	require.NoError(t, check("1.2.0"))
	refused(t, check("1.0.0"), "gateway version 1.0 unsupported, minimum 1.1")
	e.minVersion(t, "1.0.0")
	require.NoError(t, check("1.0.0"))
}

func TestEnrollDevServerSkipsPolicy(t *testing.T) {
	serverVersion(t, "dev")
	e := gwSetup(t)
	tok := e.token(t, e.newPool(t, "edge").ID, 1)
	_, err := e.enrollVersion(t, tok, "0.1.0")
	require.NoError(t, err)
	require.NoError(t, e.gw.CheckVersion(context.Background(), e.org, "dev"))
}

// A minimum above the server's own version counts too, also for the embedded
// gateway, which joins with a system token and has the server's version.
func TestMinVersionAboveServer(t *testing.T) {
	serverVersion(t, "1.5.0")
	e := gwSetup(t)
	tok, err := e.gw.CreateSystemJoinToken(context.Background(), e.org)
	require.NoError(t, err)
	require.NoError(t, e.gw.CheckVersion(context.Background(), e.org, version.Version))
	e.minVersion(t, "1.6.0")
	_, err = e.enrollVersion(t, tok, version.Version)
	refused(t, err, "gateway version 1.5 unsupported, minimum 1.6")
	refused(t, e.gw.CheckVersion(context.Background(), e.org, version.Version), "gateway version 1.5 unsupported, minimum 1.6")
	assert.Equal(t, 0, e.uses(t, tok))
}

func TestListVersionStatus(t *testing.T) {
	e := gwRPCSetup(t)
	tok := e.token(t, e.newPool(t, "edge").ID, 10)
	want := map[uuid.UUID]version.Status{}
	for v, st := range map[string]version.Status{"1.5.0": version.StatusOK, "1.3.0": version.StatusDeprecated, "1.2.0": version.StatusUnsupported} {
		en, err := e.enrollVersion(t, tok, v) // the server is a dev build still: it takes every version
		require.NoError(t, err)
		want[en.InstanceID] = st
	}
	serverVersion(t, "1.5.0")

	pools, err := e.gw.List(e.ctx)
	require.NoError(t, err)
	got := map[uuid.UUID]version.Status{}
	for _, in := range pools[0].Instances {
		got[in.ID] = in.VersionStatus
	}
	assert.Equal(t, want, got)

	res, err := e.admin.ListGateways(context.Background(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	clear(got)
	for _, in := range res.Msg.GetGateways()[0].GetInstances() {
		got[uuid.MustParse(in.GetId())] = version.Status(in.GetVersionStatus())
	}
	assert.Equal(t, want, got)
}
