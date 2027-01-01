package tenancy

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/argon2"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Profile and second factors act on the caller's own user: their requests
// carry no ids of B (except an account deletion token); the attack and the
// control both run as A and B's data must stay unchanged.
func init() {
	autos("ProfileService", "GetProfile")
	// The attack changes the password (no id of B in it); the control
	// changes it again.
	profile("ChangePassword", spec{seed: knownPassword, tmpl: func(_ testing.TB, e Env, tn werbottest.Tenant) string {
		from := map[bool]string{true: password, false: password + "-next"}[tn.ID == e.B.ID]
		return `{"currentPassword": "` + from + `", "newPassword": "` + from + `-next"}`
	}})
	profile("UpdateProfile", spec{tmpl: func(t testing.TB, e Env, _ werbottest.Tenant) string {
		var email string
		require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", e.A.Owner).Scan(&email))
		return `{"name": "renamed", "email": "` + email + `"}`
	}})
	profile("CancelEmailChange", spec{})
	// The owner is A's sole owner: the member deletes their account, with
	// B's member's token in the attack.
	profile("RequestAccountDeletion", spec{as: asMember})
	profile("ConfirmAccountDeletion", spec{as: asMember, seed: deletionToken,
		tmpl: func(_ testing.TB, _ Env, tn werbottest.Tenant) string { return `{"token": "` + deletionRaw(tn) + `"}` }})

	autos("MFAService", "BeginWebAuthnRegistration", "DeleteFactor", "EnrollTOTP", "GenerateRecoveryCodes", "ListFactors")
	Case("/werbot.v1.MFAService/FinishWebAuthnRegistration", spec{tmpl: fixed(`{"name": "key", "attestation": "e30="}`)}.run)
	Case("/werbot.v1.MFAService/ConfirmTOTP", confirmTOTP)
	Case("/werbot.v1.AuthService/BeginStepUp", func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		enrollTOTP(t, e, true)
		spec{}.run(t, e, m)
	})
	Case("/werbot.v1.AuthService/CompleteStepUp", func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		secret := enrollTOTP(t, e, true)
		spec{tmpl: totpCodes(t, secret, "totpCode")}.run(t, e, m)
	})

	autos("MFAChallengeService", "GetChallenge")
	Case("/werbot.v1.MFAChallengeService/ConfirmChallenge", spec{tmpl: fixed(`{"webauthnAssertion": "e30="}`)}.run)
}

func profile(method string, s spec) { Case("/werbot.v1.ProfileService/"+method, s.run) }

// password is the current password knownPassword gives A's owner.
const password = "tenancy-password"

// knownPassword stores password as A's owner's password (argon2id with the
// smallest parameters: verification reads them from the hash).
func knownPassword(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	if isB {
		return nil
	}
	salt := make([]byte, 16)
	key := argon2.IDKey([]byte(password), salt, 1, 8, 1, 32)
	hash := fmt.Sprintf("$argon2id$v=%d$m=8,t=1,p=1$%s$%s", argon2.Version,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
	_, err := e.Srv.Pool.Exec(t.Context(), "UPDATE users SET password_hash = $1 WHERE id = $2", hash, tn.Owner)
	require.NoError(t, err)
	return nil
}

// deletionRaw is the account deletion token deletionToken gives tn's member.
func deletionRaw(tn werbottest.Tenant) string { return "tenancy-" + tn.ID.String() }

// deletionToken stores an account deletion token of tn's member as
// RequestAccountDeletion does (sha256 of the raw token). B's stays in place
// across methods: the token is unique by hash.
func deletionToken(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	hash := sha256.Sum256([]byte(deletionRaw(tn)))
	_, err := e.Srv.Pool.Exec(t.Context(), `INSERT INTO one_time_token (kind, org_id, user_id, token_hash, expires_at)
		VALUES ('account_deletion', $1, $2, $3, now() + interval '1 hour') ON CONFLICT DO NOTHING`, tn.ID, tn.Member, hash[:])
	require.NoError(t, err)
	return nil
}

// enrollTOTP enrolls a TOTP secret of A's owner through the API (confirm:
// confirmed with the code of the previous step) and returns the secret.
func enrollTOTP(t testing.TB, e Env, confirm bool) string {
	t.Helper()
	c := werbotv1connect.NewMFAServiceClient(e.Srv.ClientAs(t, e.A, e.A.Owner), e.Srv.URL)
	res, err := c.EnrollTOTP(t.Context(), connect.NewRequest(&werbotv1.EnrollTOTPRequest{}))
	require.NoError(t, err)
	secret := res.Msg.GetSecret()
	if confirm {
		// The code of the previous step is refused once the next step begins: not in the last 3
		// seconds of one.
		if left := 30 - time.Now().Unix()%30; left <= 3 {
			time.Sleep(time.Duration(left) * time.Second)
		}
		_, err = c.ConfirmTOTP(t.Context(), connect.NewRequest(&werbotv1.ConfirmTOTPRequest{Code: totpCode(t, secret, -1)}))
		require.NoError(t, err)
	}
	return secret
}

// totpCode is the code of secret at the step now + steps.
func totpCode(t testing.TB, secret string, steps int) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, time.Now().Add(time.Duration(steps)*30*time.Second),
		totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	require.NoError(t, err)
	return code
}

// totpCodes is a template with field set to a code of secret newer than the
// one enrollTOTP spent: the current step for the attack, the next for the
// control (each step is accepted once).
func totpCodes(t testing.TB, secret, field string) func(testing.TB, Env, werbottest.Tenant) string {
	attack, control := totpCode(t, secret, 0), totpCode(t, secret, 1)
	return func(_ testing.TB, e Env, tn werbottest.Tenant) string {
		if tn.ID == e.B.ID {
			return `{"` + field + `": "` + attack + `"}`
		}
		return `{"` + field + `": "` + control + `"}`
	}
}

// confirmTOTP: A's owner enrolls; the attack sends a code of no step (the
// enrollment stays pending), the control the current code.
func confirmTOTP(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	secret := enrollTOTP(t, e, false)
	code := totpCode(t, secret, 0)
	spec{tmpl: func(_ testing.TB, e Env, tn werbottest.Tenant) string {
		if tn.ID == e.B.ID {
			return `{"code": "` + wrongCode(code) + `"}`
		}
		return `{"code": "` + code + `"}`
	}}.run(t, e, m)
}

// wrongCode is a six-digit code other than code.
func wrongCode(code string) string {
	if code == "000000" {
		return "111111"
	}
	return "000000"
}
