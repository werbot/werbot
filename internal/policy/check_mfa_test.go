package policy

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The factor of the caller meets an MFA rule while it is young enough and
// strong enough; without a binding no factor helps.
func TestCheckAccessMFA(t *testing.T) {
	e := setup(t)
	id := e.resource(t, e.org)
	check := func(age time.Duration, method string) Decision {
		t.Helper()
		d, err := e.svc.CheckAccessMFA(e.ctx, e.org, e.owner, id, ip10, age, method, uuid.Nil)
		require.NoError(t, err)
		return d
	}
	assert.False(t, check(0, "webauthn").Allow, "no binding")
	assert.Empty(t, check(0, "webauthn").Obligations)
	e.bind(e.org, e.owner, id)
	require.True(t, check(0, "").Allow, "positive control: no rule")

	rule, err := e.svc.CreateMFARule(e.ctx, e.org, MFARuleInput{Name: "any", Subjects: Subjects{AllUsers: true},
		Selector: Selector{ResourceIDs: []uuid.UUID{id}}, MaxAge: time.Minute, Strength: "any"})
	require.NoError(t, err)
	for _, c := range []struct {
		age    time.Duration
		method string
		allow  bool
	}{{0, "", false}, {0, "totp", true}, {59 * time.Second, "totp", true}, {time.Minute, "totp", false}, {-time.Second, "totp", false}} {
		d := check(c.age, c.method)
		assert.Equal(t, c.allow, d.Allow, "%v %q", c.age, c.method)
		if !c.allow {
			assert.Equal(t, []string{ObligationMFA}, d.Obligations, "%v %q", c.age, c.method)
		}
	}
	require.NoError(t, e.svc.DeleteMFARule(e.ctx, e.org, rule.ID))
	_, err = e.svc.CreateMFARule(e.ctx, e.org, MFARuleInput{Name: "passkey", Subjects: Subjects{AllUsers: true},
		Selector: Selector{ResourceIDs: []uuid.UUID{id}}, MaxAge: time.Minute, Strength: "webauthn"})
	require.NoError(t, err)
	assert.True(t, check(0, "webauthn").Allow)
	d := check(0, "totp")
	assert.False(t, d.Allow)
	assert.Equal(t, []string{ObligationMFA}, d.Obligations)

	_, err = e.svc.CheckAccessMFA(e.ctx, e.org, e.owner, uuid.New(), ip10, 0, "", uuid.Nil)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
}
