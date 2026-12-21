package session

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// app.open records header_sso_unverified only when true; a check that fails
// opens nothing.
func TestOpenAppHeaderSSOCheck(t *testing.T) {
	e := newAppEnv(t)
	var unverified bool
	var fail error
	var asked []uuid.UUID
	e.svc.SetHeaderSSOCheck(func(_ context.Context, org, resource uuid.UUID) (bool, error) {
		asked = append(asked, org, resource)
		return unverified, fail
	})
	open := func() error {
		_, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site, State: testState})
		return err
	}
	count := func(where string) int {
		return e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'app.open' AND "+where)
	}

	require.NoError(t, open())
	assert.Equal(t, []uuid.UUID{e.f.OrgID, e.site}, asked, "the check is asked about the caller's resource")
	assert.Zero(t, count("data ? 'header_sso_unverified'"))
	unverified = true
	require.NoError(t, open())
	assert.Equal(t, 1, count("data -> 'header_sso_unverified' = 'true'::jsonb"))

	fail = errors.New("boom")
	require.ErrorIs(t, open(), fail)
	assert.Equal(t, 2, count("true"))
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM app_login_code"))
}
