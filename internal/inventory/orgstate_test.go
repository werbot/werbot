package inventory_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

func (e env) setState(t *testing.T, org uuid.UUID, state string) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", org, state)
	require.NoError(t, err)
}

// inactive are the states nothing enrolls in, with their refusals.
var inactive = map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion}

// TestEnrollInactiveOrg: no gateway instance enrolls in an organization that is
// not active and the token keeps its use; an enrolled instance goes on renewing
// its certificate and reporting, and another organization's instances enroll.
func TestEnrollInactiveOrg(t *testing.T) {
	e := gwSetup(t)
	token := func(uses int) string {
		g := e.newPool(t, "edge-"+uuid.NewString()[:8])
		_, tok, _, err := e.gw.CreateJoinToken(e.ctx, g.ID, 0, uses)
		require.NoError(t, err)
		return tok
	}
	tok := token(3)
	ctxB, _ := e.otherOrg(t)
	poolB, err := e.gw.Create(ctxB, "edge")
	require.NoError(t, err)
	_, tokB, _, err := e.gw.CreateJoinToken(ctxB, poolB.ID, 0, 0)
	require.NoError(t, err)
	old := e.enroll(t, tok, "gw-old")
	for state, want := range inactive {
		e.setState(t, e.org, state)
		_, err := e.gw.Enroll(t.Context(), enrollReq(tok, csr(t), "gw-new"))
		require.ErrorIs(t, err, want)
		assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.Equal(t, 1, e.uses(t, tok), "the token is not spent")
		assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_instance WHERE org_id = $1", e.org))

		pem, err := e.gw.Renew(t.Context(), old.InstanceID, csr(t))
		require.NoError(t, err, "a renewal")
		_, err = e.gw.Authenticate(t.Context(), old.GatewayID, old.InstanceID, parseCert(t, pem).SerialNumber.Text(16))
		require.NoError(t, err)
		require.NoError(t, e.gw.Heartbeat(t.Context(), old.InstanceID, "v0.1.0", nil, nil))
		e.enroll(t, tokB, "gw-b-"+state)
	}
	e.setState(t, e.org, orgstate.Active)
	e.enroll(t, tok, "gw-new")
	assert.Equal(t, 2, e.uses(t, tok))
}

// TestEnrollHostInactiveOrg: no host enrolls in an organization that is not active,
// neither a new one nor one that is known, and the token keeps its use; an enrolled
// host goes on renewing its certificate, and another organization's hosts enroll.
func TestEnrollHostInactiveOrg(t *testing.T) {
	e := setupHosts(t)
	id, known := e.enrolledHost(t, "known.example")
	b := e
	b.ctx, b.org = gwEnv{env: e.env}.otherOrg(t)
	for state, want := range inactive {
		e.setState(t, e.org, orgstate.Active)
		tok, raw := e.joinToken(t, nil, 1)
		fresh := newSigner(t)
		first, again := enrollIn(raw, fresh.PublicKey(), state+".example"), enrollIn(raw, known.PublicKey(), "known.example")
		first.Signature, again.Signature = signEnroll(t, fresh, first), signEnroll(t, known, again)

		e.setState(t, e.org, state)
		before := e.host(t, id)
		_, err := e.hosts.Enroll(t.Context(), first)
		require.ErrorIs(t, err, want, "a new host")
		_, err = e.hosts.Enroll(t.Context(), again)
		require.ErrorIs(t, err, want, "a known host")
		assert.Zero(t, e.uses(t, tok.ID), "the token is not spent")
		assert.Equal(t, before, e.host(t, id))
		_, err = renew(t, e.hosts, id, known)
		require.NoError(t, err, "a renewal")
		b.enrolledHost(t, state+".example")

		e.setState(t, e.org, orgstate.Active)
		_, err = e.hosts.Enroll(t.Context(), first)
		require.NoError(t, err, "active again")
	}
}

// TestRefusedHostEnrollMakesNoCA: an enrollment that an organization refuses does
// not ask its CA, which would make the keys of an organization that has none yet.
// A suspension that comes while the certificate is signed refuses it as well.
func TestRefusedHostEnrollMakesNoCA(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 1)
	s := newSigner(t)
	in := enrollIn(raw, s.PublicKey(), "new.example")
	in.Signature = signEnroll(t, s, in)
	cas := func() int { return e.count(t, "SELECT count(*) FROM org_ca WHERE org_id = $1", e.org) }
	for state, want := range inactive {
		e.setState(t, e.org, state)
		_, err := e.hosts.Enroll(t.Context(), in)
		require.ErrorIs(t, err, want)
		assert.Zero(t, cas(), state)
	}

	e.setState(t, e.org, orgstate.Active)
	e.ca.onSign = func() { e.setState(t, e.org, orgstate.Suspended) }
	_, err := e.hosts.Enroll(t.Context(), in)
	require.ErrorIs(t, err, orgstate.ErrSuspended)
	assert.Zero(t, e.uses(t, tok.ID))
	assert.Equal(t, 2, cas(), "control: an active organization gets them")
	e.setState(t, e.org, orgstate.Active)
	_, err = e.hosts.Enroll(t.Context(), in)
	require.NoError(t, err, "active again")
}
