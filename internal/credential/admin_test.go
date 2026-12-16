package credential_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	_ "github.com/werbot/werbot/internal/connector/ssh" // the type of the fixture resource
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const adminMarker = "pw-marker-admin"

// auditData is every audit_event.data of resource res with action, as text.
func auditData(t *testing.T, e storeEnv, res uuid.UUID, action string) string {
	t.Helper()
	var data string
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT coalesce(string_agg(data::text, ' '), '') FROM audit_event WHERE action = $1 AND data->>'resource_id' = $2",
		action, res.String()).Scan(&data))
	return data
}

// TestSetAdminCredential: SetAdmin stores the admin slot with its login
// name (a value or a ref, exactly one); Reveal returns the name with it;
// the primary slot stays; Set and SetRef refuse the admin slot; audit holds
// slot and username, never the value; Clear removes it.
func TestSetAdminCredential(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	org, res := e.f.OrgID, e.f.ResourceID
	require.NoError(t, e.svc.Set(e.ctx, org, res, credential.SlotPrimary, connector.CredentialPassword, []byte("primary-pw")))

	require.NoError(t, e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialPassword, []byte(adminMarker), ""))
	got, err := e.svc.Reveal(e.ctx, org, res, credential.SlotAdmin)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialPassword, Value: []byte(adminMarker), Username: "wb_admin", Version: got.Version}, got)
	primary, err := e.svc.Reveal(e.ctx, org, res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialPassword, Value: []byte("primary-pw"), Version: primary.Version}, primary,
		"the primary slot is untouched and has no username")

	kinds, names, err := e.svc.Admins(e.ctx, org, []uuid.UUID{res, uuid.New()})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]connector.CredentialKind{res: connector.CredentialPassword}, kinds)
	assert.Equal(t, map[uuid.UUID]string{res: "wb_admin"}, names)
	kinds, names, err = e.svc.Admins(e.ctx, dbtest.Org(t, e.pool), []uuid.UUID{res})
	require.NoError(t, err)
	assert.Empty(t, kinds, "only rows of the organization")
	assert.Empty(t, names)

	set := auditData(t, e, res, "credential.set")
	assert.Contains(t, set, `"slot": "admin"`)
	assert.Contains(t, set, `"username": "wb_admin"`)
	assert.NotContains(t, set, adminMarker)

	require.NoError(t, e.svc.SetAdmin(e.ctx, org, res, "wb.admin@x$-1", connector.CredentialPassword, nil, appRef))
	got, err = e.svc.Reveal(e.ctx, org, res, credential.SlotAdmin)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialPassword, Ref: appRef, Username: "wb.admin@x$-1", Version: got.Version}, got)

	require.NoError(t, e.svc.Clear(e.ctx, org, res, credential.SlotAdmin))
	_, err = e.svc.Reveal(e.ctx, org, res, credential.SlotAdmin)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Contains(t, auditData(t, e, res, "credential.clear"), `"username": "wb.admin@x$-1"`)
	_, err = e.svc.Reveal(e.ctx, org, res, credential.SlotPrimary)
	require.NoError(t, err, "clearing admin keeps primary")
}

// TestSetAdminCredentialRefuses: a missing or malformed login name, a value
// and a ref together or neither, and the admin slot through Set or SetRef
// are invalid; a refused request stores nothing.
func TestSetAdminCredentialRefuses(t *testing.T) {
	e := storeSetup(t)
	org, res := e.f.OrgID, e.f.ResourceID
	pw := []byte(adminMarker)
	for name, err := range map[string]error{
		"empty":      e.svc.SetAdmin(e.ctx, org, res, "", connector.CredentialPassword, pw, ""),
		"space":      e.svc.SetAdmin(e.ctx, org, res, "a b", connector.CredentialPassword, pw, ""),
		"leading":    e.svc.SetAdmin(e.ctx, org, res, "-admin", connector.CredentialPassword, pw, ""),
		"129 chars":  e.svc.SetAdmin(e.ctx, org, res, strings.Repeat("a", 129), connector.CredentialPassword, pw, ""),
		"both":       e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialPassword, pw, appRef),
		"neither":    e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialPassword, nil, ""),
		"bad value":  e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialPrivateKey, pw, ""),
		"Set admin":  e.svc.Set(e.ctx, org, res, credential.SlotAdmin, connector.CredentialPassword, pw),
		"SetRef adm": e.svc.SetRef(e.ctx, org, res, credential.SlotAdmin, connector.CredentialPassword, appRef),
	} {
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.NotContains(t, err.Error(), adminMarker, name)
	}
	require.ErrorContains(t, e.svc.Set(e.ctx, org, res, credential.SlotAdmin, connector.CredentialPassword, pw), "admin credential requires a username")
	require.ErrorContains(t, e.svc.SetAdmin(e.ctx, org, res, "", connector.CredentialPassword, pw, ""), "admin credential requires a username")
	require.ErrorContains(t, e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialAPIKey, []byte("key"), ""),
		`credential kind "api_key" is not accepted by type "ssh"`)
	require.ErrorContains(t, e.svc.SetAdmin(e.ctx, org, res, "wb_admin", connector.CredentialAPIKey, nil, appRef),
		`credential kind "api_key" is not accepted by type "ssh"`, "a ref too")
	require.ErrorIs(t, e.svc.SetAdmin(e.ctx, org, uuid.New(), "wb_admin", connector.CredentialPassword, pw, ""), apperr.ErrNotFound,
		"a resource of no organization")
	require.ErrorIs(t, e.svc.SetAdmin(e.ctx, dbtest.Org(t, e.pool), res, "wb_admin", connector.CredentialAPIKey, []byte("key"), ""), apperr.ErrNotFound,
		"a resource of another organization, its type unread")
	_, err := e.svc.Reveal(e.ctx, org, res, credential.SlotAdmin)
	require.ErrorIs(t, err, apperr.ErrNotFound, "nothing stored")

	require.NoError(t, e.svc.SetAdmin(e.ctx, org, res, strings.Repeat("a", 128), connector.CredentialPassword, pw, ""), "128 chars fit")
}
