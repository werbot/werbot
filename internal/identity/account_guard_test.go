package identity

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/webauthntest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// accountStand serves the account services behind Middleware and
// GuardSharedAccount.
type accountStand struct {
	svc     *Service
	pool    *pgxpool.Pool
	q       *dbtest.Mails
	profile werbotv1connect.ProfileServiceClient
	keys    werbotv1connect.SSHKeyServiceClient
	mfa     werbotv1connect.MFAServiceClient
}

func newAccountStand(t *testing.T) accountStand {
	t.Helper()
	svc, pool, q := newTestService(t)
	h := NewHandler(svc)
	opts := connect.WithInterceptors(GuardSharedAccount(svc))
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewProfileServiceHandler(h, opts))
	mux.Handle(werbotv1connect.NewSSHKeyServiceHandler(h, opts))
	mux.Handle(werbotv1connect.NewMFAServiceHandler(h, opts))
	srv := httptest.NewServer(Middleware(svc, nil)(mux))
	t.Cleanup(srv.Close)
	hc := srv.Client()
	return accountStand{svc: svc, pool: pool, q: q, profile: werbotv1connect.NewProfileServiceClient(hc, srv.URL),
		keys: werbotv1connect.NewSSHKeyServiceClient(hc, srv.URL), mfa: werbotv1connect.NewMFAServiceClient(hc, srv.URL)}
}

// accountCall is one valid call of an account procedure.
type accountCall struct {
	procedure string
	run       func() error
}

// call is the accountCall of method with msg and the session token.
func call[Req, Res any](procedure, token string, method func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), msg *Req) accountCall {
	return accountCall{procedure, func() error {
		_, err := method(context.Background(), cookieReq(msg, token))
		return err
	}}
}

// calls prepares the account of the user of token (a key, a pending TOTP
// secret, an open passkey ceremony, a deletion link) and returns one valid
// call of every account procedure; run in order, each of them succeeds.
func (s accountStand) calls(t *testing.T, token string) []accountCall {
	t.Helper()
	p := sessionOf(t, s.svc, token)
	ctx := principal.With(t.Context(), p)
	old, _ := newEd25519(t, "old")
	added, _ := newEd25519(t, "new")
	key, err := s.svc.AddSSHKey(ctx, "", old)
	require.NoError(t, err)
	totp, err := s.svc.EnrollTOTP(ctx, p)
	require.NoError(t, err)
	opts, err := s.svc.BeginWebAuthnRegistration(ctx, p)
	require.NoError(t, err)
	u, err := s.svc.Profile(ctx)
	require.NoError(t, err)
	confirm := call(werbotv1connect.MFAServiceConfirmTOTPProcedure, token, s.mfa.ConfirmTOTP, &werbotv1.ConfirmTOTPRequest{})
	confirm.run = func() error { // the code of the moment
		_, err := s.mfa.ConfirmTOTP(context.Background(), cookieReq(&werbotv1.ConfirmTOTPRequest{Code: codeAt(t, totp.Secret, currentStep())}, token))
		return err
	}
	return []accountCall{
		call(werbotv1connect.ProfileServiceUpdateProfileProcedure, token, s.profile.UpdateProfile, &werbotv1.UpdateProfileRequest{Name: "New", Email: u.Email}),
		call(werbotv1connect.SSHKeyServiceAddSSHKeyProcedure, token, s.keys.AddSSHKey, &werbotv1.AddSSHKeyRequest{PublicKey: added}),
		call(werbotv1connect.SSHKeyServiceUpdateSSHKeyProcedure, token, s.keys.UpdateSSHKey, &werbotv1.UpdateSSHKeyRequest{Id: key.ID.String(), Name: "renamed"}),
		call(werbotv1connect.SSHKeyServiceDeleteSSHKeyProcedure, token, s.keys.DeleteSSHKey, &werbotv1.DeleteSSHKeyRequest{Id: key.ID.String()}),
		confirm,
		call(werbotv1connect.MFAServiceDeleteFactorProcedure, token, s.mfa.DeleteFactor, &werbotv1.DeleteFactorRequest{Id: "totp"}),
		call(werbotv1connect.MFAServiceEnrollTOTPProcedure, token, s.mfa.EnrollTOTP, &werbotv1.EnrollTOTPRequest{}),
		call(werbotv1connect.MFAServiceFinishWebAuthnRegistrationProcedure, token, s.mfa.FinishWebAuthnRegistration,
			&werbotv1.FinishWebAuthnRegistrationRequest{Name: "YubiKey", Attestation: webauthntest.New(t, testOrigin).Create(opts)}),
		call(werbotv1connect.MFAServiceBeginWebAuthnRegistrationProcedure, token, s.mfa.BeginWebAuthnRegistration, &werbotv1.BeginWebAuthnRegistrationRequest{}),
		call(werbotv1connect.MFAServiceGenerateRecoveryCodesProcedure, token, s.mfa.GenerateRecoveryCodes, &werbotv1.GenerateRecoveryCodesRequest{}),
		call(werbotv1connect.ProfileServiceChangePasswordProcedure, token, s.profile.ChangePassword,
			&werbotv1.ChangePasswordRequest{CurrentPassword: testPassword, NewPassword: "new correct horse"}),
		call(werbotv1connect.ProfileServiceCancelEmailChangeProcedure, token, s.profile.CancelEmailChange, &werbotv1.CancelEmailChangeRequest{}),
		call(werbotv1connect.ProfileServiceRequestAccountDeletionProcedure, token, s.profile.RequestAccountDeletion, &werbotv1.RequestAccountDeletionRequest{}),
		call(werbotv1connect.ProfileServiceConfirmAccountDeletionProcedure, token, s.profile.ConfirmAccountDeletion,
			&werbotv1.ConfirmAccountDeletionRequest{Token: deletionToken(ctx, t, s.svc, s.q)}),
	}
}

// state is every row an account procedure writes, except the sessions' own
// last use.
func (s accountStand) state(t *testing.T) []string {
	t.Helper()
	return one[[]string](t, s.pool, `SELECT array_agg(x ORDER BY x) FROM (
		SELECT u::text AS x FROM users u UNION ALL SELECT k::text FROM user_ssh_key k UNION ALL SELECT f::text FROM totp_secret f
		UNION ALL SELECT w::text FROM webauthn_credential w UNION ALL SELECT r::text FROM mfa_recovery_code r
		UNION ALL SELECT c::text FROM webauthn_ceremony c UNION ALL SELECT o::text FROM one_time_token o
		UNION ALL SELECT s.id::text FROM user_session s UNION ALL SELECT a.id::text FROM audit_event a) s`)
}

// TestBoundSessionAccountGuard: a session bound to an organization changes
// nothing of an account that also belongs to another one; with a single
// membership it changes everything, and so does another session of the shared
// account. A disabled membership counts, and so does an instance admin, whose
// account is of the whole installation, with a single membership.
func TestBoundSessionAccountGuard(t *testing.T) {
	s := newAccountStand(t)
	acme, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	alice := seedUser(t, s.pool, acme, "alice", principal.RoleMember)
	seedUser(t, s.pool, acme, "bob", principal.RoleMember)
	allWork := func(calls []accountCall, why string) {
		t.Helper()
		for _, c := range calls {
			require.NoError(t, c.run(), "%s: %s", why, c.procedure)
		}
	}

	single := boundSession(t, s.svc, s.pool, acme, "bob@example.com")
	require.True(t, sessionOf(t, s.svc, single).IdPBound)
	allWork(s.calls(t, single), "bound, one membership")

	bound := boundSession(t, s.svc, s.pool, acme, "alice@example.com")
	calls := s.calls(t, bound)
	join(t, s.pool, other, alice, principal.RoleMember)
	refused := func(why string) {
		t.Helper()
		var procedures []string
		before := s.state(t)
		for _, c := range calls {
			err := c.run()
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "%s: %s: %v", why, c.procedure, err)
			require.ErrorContains(t, err, "this sign-in cannot change an account shared with another organization", c.procedure)
			require.Equal(t, before, s.state(t), "%s: %s", why, c.procedure)
			procedures = append(procedures, c.procedure)
		}
		assert.ElementsMatch(t, slices.Collect(maps.Keys(accountProcedures)), procedures, "every guarded procedure")
	}
	refused("shared")
	_, err := s.pool.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'manual' WHERE org_id = $1 AND user_id = $2", other, alice)
	require.NoError(t, err)
	refused("shared, disabled there")

	free := sessionIn(t, s.svc, s.pool, alice, acme)
	allWork(s.calls(t, free), "another session of the shared account")

	admin := seedUser(t, s.pool, acme, "admin", principal.RoleMember)
	calls = s.calls(t, boundSession(t, s.svc, s.pool, acme, "admin@example.com"))
	for _, login := range []string{"dave", "erin"} { // the last one cannot be deleted
		setInstanceAdmin(t, s.pool, seedUser(t, s.pool, other, login, principal.RoleMember), true)
	}
	setInstanceAdmin(t, s.pool, admin, true)
	refused("an instance admin")
	allWork(s.calls(t, sessionIn(t, s.svc, s.pool, admin, acme)), "another session of the instance admin")
}

// TestAccountGuardQueries: the guard asks the database only for a bound
// session and an account procedure, and a failure refuses the call.
func TestAccountGuardQueries(t *testing.T) {
	svc, _, p := newMFATest(t)
	svc.pool.Close()
	run := func(p principal.Principal, procedure string) (ran bool, err error) {
		next := connect.UnaryFunc(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
			ran = true
			return nil, nil //nolint:nilnil // the response is not read
		})
		req := procRequest[werbotv1.AddSSHKeyRequest]{Request: connect.NewRequest(&werbotv1.AddSSHKeyRequest{}), proc: procedure}
		_, err = GuardSharedAccount(svc).WrapUnary(next)(principal.With(t.Context(), p), req)
		return ran, err
	}
	ran, err := run(p, werbotv1connect.SSHKeyServiceAddSSHKeyProcedure)
	require.NoError(t, err)
	assert.True(t, ran, "not bound")
	p.IdPBound = true
	ran, err = run(p, werbotv1connect.SSHKeyServiceListSSHKeysProcedure)
	require.NoError(t, err)
	assert.True(t, ran, "a read")
	ran, err = run(p, werbotv1connect.SSHKeyServiceAddSSHKeyProcedure)
	require.Error(t, err)
	assert.False(t, ran, "the store does not answer")
}

// TestAccountProceduresClassified: every method of the services that manage
// the caller's own account is guarded or named here as a read; a guarded one
// is unary, as GuardSharedAccount sees no stream.
func TestAccountProceduresClassified(t *testing.T) {
	reads := []string{
		werbotv1connect.ProfileServiceGetProfileProcedure,
		werbotv1connect.SSHKeyServiceListSSHKeysProcedure,
		werbotv1connect.MFAServiceListFactorsProcedure,
	}
	seen := 0
	for _, svc := range []protoreflect.ServiceDescriptor{
		werbotv1.File_werbot_v1_profile_proto.Services().ByName("ProfileService"),
		werbotv1.File_werbot_v1_ssh_key_proto.Services().ByName("SSHKeyService"),
		werbotv1.File_werbot_v1_mfa_proto.Services().ByName("MFAService"),
	} {
		for i := range svc.Methods().Len() {
			m := svc.Methods().Get(i)
			procedure := "/" + string(svc.FullName()) + "/" + string(m.Name())
			read := slices.Contains(reads, procedure)
			assert.NotEqual(t, read, accountProcedures[procedure], "%s: guarded or a read", procedure)
			assert.False(t, m.IsStreamingClient() || m.IsStreamingServer(), procedure)
			if read {
				assert.True(t, strings.HasPrefix(string(m.Name()), "Get") || strings.HasPrefix(string(m.Name()), "List"), procedure)
			}
			seen++
		}
	}
	assert.Equal(t, seen, len(accountProcedures)+len(reads), "no name of another service")
}
