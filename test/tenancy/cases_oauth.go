package tenancy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// OAuthConsentService decides a CLI sign-in that is still pending: anyone
// with its id or user code may approve it as themselves. A request that a
// user of B already approved is B's: A gets NotFound for it and it stays
// unchanged, while the control decides a pending request of A's.
func init() {
	for _, m := range []string{"GetAuthRequest", "ApproveAuthRequest", "DenyAuthRequest"} {
		Case("/werbot.v1.OAuthConsentService/"+m, spec{seed: authRequest}.run)
	}
	for _, m := range []string{"LookupDeviceCode", "ApproveDeviceCode", "DenyDeviceCode"} {
		Case("/werbot.v1.OAuthConsentService/"+m, spec{seed: deviceCode, tmpl: func(_ testing.TB, _ Env, tn werbottest.Tenant) string {
			return `{"userCode": "` + userCode(tn) + `"}`
		}}.run)
	}
}

// authRequest stores a CLI sign-in: approved by B's owner for B, pending
// for A.
func authRequest(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	user, org := approvedBy(tn, isB)
	var id uuid.UUID
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `INSERT INTO oauth_auth_request
		(client_id, redirect_uri, code_challenge, scopes, client_hostname, user_id, org_id, expires_at)
		VALUES ('werbot-cli', 'http://127.0.0.1/callback', 'tenancy', '{openid}', $1, $2, $3, now() + interval '1 hour')
		RETURNING id`, tn.Name, user, org).Scan(&id))
	return map[string]uuid.UUID{"OAuthConsentService.id": id}
}

// deviceCode stores the device sign-in of userCode(tn): approved by B's
// owner for B (once per run), pending for A.
func deviceCode(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	user, org := approvedBy(tn, isB)
	status := map[bool]string{true: "approved", false: "pending"}[isB]
	_, err := e.Srv.Pool.Exec(t.Context(), `INSERT INTO oauth_device_code
		(device_code_hash, user_code, client_id, scopes, client_hostname, user_id, org_id, status, expires_at)
		VALUES (uuid_send(gen_random_uuid()), $1, 'werbot-cli', '{openid}', $2, $3, $4, $5, now() + interval '1 hour')
		ON CONFLICT (user_code) DO NOTHING`, userCode(tn), tn.Name, user, org, status)
	require.NoError(t, err)
	return nil
}

// approvedBy is who decided a sign-in of tn: B's owner in B, nobody in A.
func approvedBy(tn werbottest.Tenant, isB bool) (user, org *uuid.UUID) {
	if isB {
		return &tn.Owner, &tn.ID
	}
	return nil, nil
}

// userCode is the device user code (XXXX-XXXX of the base-20 letters) of tn.
func userCode(tn werbottest.Tenant) string {
	const letters = "BCDFGHJKLMNPQRSTVWXZ"
	code := make([]byte, 0, 9)
	for i, b := range tn.ID[8:] {
		if i == 4 {
			code = append(code, '-')
		}
		code = append(code, letters[int(b)%len(letters)])
	}
	return string(code)
}
