package app

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/samlidp/samltest"
	"github.com/werbot/werbot/sdk"
)

// consoleRig is AppService as mountApps composes it over a stage4, a console
// of the organization and a member with a browser session and a binding.
type consoleRig struct {
	stage4
	ctx     context.Context
	console uuid.UUID
	user    principal.Principal // the caller of every call
	client  werbotv1connect.AppServiceClient
}

func newConsoleRig(t *testing.T, s stage4) *consoleRig {
	t.Helper()
	ctx, org, user := s.org(t, "owner")
	res, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "gcp", Type: "gcp_console",
		Config: &gcpconsolev1.Config{SpEntityId: "https://sp.example.test/metadata", AcsUrl: "https://sp.example.test/acs"}})
	require.NoError(t, err)
	r := &consoleRig{stage4: s, ctx: ctx, console: res.ID}
	r.user = r.browser(t, org, user)
	s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: res.ID.String()})

	mux := http.NewServeMux()
	idp := newSAMLProvider(config.Config{PublicURL: "https://werbot.example.test", WebURL: "https://ui.example.test"}, s.d)
	mountApps(mux, s.d, nil, idp, connect.WithInterceptors(validate.NewInterceptor()))
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mux.ServeHTTP(w, req.WithContext(principal.With(req.Context(), r.user)))
	})))
	t.Cleanup(srv.Close)
	r.client = werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
	return r
}

// browser is user with a new browser session.
func (r *consoleRig) browser(t *testing.T, org, user uuid.UUID) principal.Principal {
	t.Helper()
	p := principal.Principal{UserID: user, OrgID: org, Role: "owner", AuthMethod: principal.AuthMethodCookie}
	require.NoError(t, r.sys.QueryRow(t.Context(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), $1, $2, now() + interval '1 day') RETURNING id`, user, org).Scan(&p.SessionID))
	return p
}

func (r *consoleRig) open(t *testing.T) (*werbotv1.ConsolePost, error) {
	t.Helper()
	res, err := r.client.OpenConsole(t.Context(), connect.NewRequest(&werbotv1.OpenConsoleRequest{ResourceId: r.console.String()}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPost(), nil
}

// refused checks the code and the exact text of a refusal that audits nothing.
func (r *consoleRig) refused(t *testing.T, code connect.Code, text, why string) {
	t.Helper()
	before := r.assertions(t)
	_, err := r.open(t)
	ce, ok := errors.AsType[*connect.Error](err)
	require.True(t, ok, why)
	assert.Equal(t, code, ce.Code(), why)
	assert.Equal(t, text, ce.Message(), why)
	assert.Equal(t, before, r.assertions(t), why)
}

func (r *consoleRig) opens(t *testing.T, why string) {
	t.Helper()
	before := r.assertions(t)
	post, err := r.open(t)
	require.NoError(t, err, why)
	assert.NotEmpty(t, post.GetSamlResponse(), why)
	assert.Equal(t, before+1, r.assertions(t), why)
}

func (r *consoleRig) assertions(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE action = 'idp.saml.assertion'").Scan(&n))
	return n
}

const consoleNotFound = "resource not found: not found"

// The composed service: a member with a binding opens the console with the
// email and team names of the member; without a binding, and under a forbid,
// the console does not show.
func TestOpenConsoleServed(t *testing.T) {
	r := newConsoleRig(t, newStage4(t, slog.New(slog.DiscardHandler)))
	team, err := r.d.Identity.CreateTeam(r.ctx, "ops")
	require.NoError(t, err)
	require.NoError(t, r.d.Identity.AddTeamMember(r.ctx, team.ID, r.user.UserID))
	claims, err := r.d.Identity.UserClaims(r.ctx, r.user.OrgID, r.user.UserID)
	require.NoError(t, err)

	post, err := r.open(t)
	require.NoError(t, err)
	assert.Equal(t, "https://sp.example.test/acs", post.GetAcsUrl())
	info, err := r.client.GetSAMLIdP(t.Context(), connect.NewRequest(&werbotv1.GetSAMLIdPRequest{}))
	require.NoError(t, err)
	block, _ := pem.Decode([]byte(info.Msg.GetCertPem()))
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	doc, err := base64.StdEncoding.DecodeString(post.GetSamlResponse())
	require.NoError(t, err)
	got := samltest.Verify(t, doc, cert)
	assert.Equal(t, info.Msg.GetEntityId(), got.Issuer)
	assert.Equal(t, r.user.UserID.String(), got.NameID)
	assert.Equal(t, map[string][]string{"email": {claims.Email}, "groups": {"ops"}}, got.Attributes)

	bound := r.user
	r.user = r.browser(t, bound.OrgID, dbtest.User(t, r.pool, bound.OrgID, "member"))
	r.refused(t, connect.CodeNotFound, consoleNotFound, "no binding")
	r.user = bound
	r.opens(t, "positive control")
	_, err = r.d.Policy.CreateCustomPolicy(r.ctx, bound.OrgID, policy.CustomPolicyInput{Name: "closed", Enabled: true,
		Cedar: `forbid (principal, action == Werbot::Action::"gcp_console.connect", resource);`})
	require.NoError(t, err)
	r.refused(t, connect.CodeNotFound, consoleNotFound, "a forbid")
}

// The network, country and schedule rules of a console are checked when it opens.
func TestOpenConsoleResourceRules(t *testing.T) {
	r := newConsoleRig(t, newStage4(t, slog.New(slog.DiscardHandler)))
	set := func(rules policy.ResourceRules) {
		t.Helper()
		rules.ResourceID = r.console
		require.NoError(t, r.d.Policy.SetRules(r.ctx, r.user.OrgID, rules))
	}
	loopback := []policy.NetworkRule{{CIDR: netip.MustParsePrefix("127.0.0.0/8"), Effect: policy.EffectAllow}}
	inThreeDays := policy.Slot{Weekday: int(time.Now().UTC().AddDate(0, 0, 3).Weekday())}
	for why, rules := range map[string]policy.ResourceRules{
		"another network": {Networks: []policy.NetworkRule{{CIDR: netip.MustParsePrefix("203.0.113.0/24"), Effect: policy.EffectAllow}}},
		"another country": {Countries: []policy.CountryRule{{Country: "DE", Effect: policy.EffectAllow}}},
		"another day":     {Schedule: []policy.Slot{inThreeDays}},
	} {
		set(rules)
		r.refused(t, connect.CodeNotFound, consoleNotFound, why)
		set(policy.ResourceRules{Networks: loopback})
		r.opens(t, "positive control after "+why)
	}
	var always []policy.Slot
	for h := range 7 * 24 {
		always = append(always, policy.Slot{Weekday: h / 24, Hour: h % 24})
	}
	set(policy.ResourceRules{Schedule: always})
	r.opens(t, "every hour of the week")
}

// recovered signs the caller in with a recovery code and returns the browser
// session of that sign-in. The caller gets the password of ownerSetup, whose
// setup ran before.
func (r *consoleRig) recovered(t *testing.T) principal.Principal {
	t.Helper()
	ctx, ids := t.Context(), r.d.Identity
	r.exec(t, "UPDATE users SET password_hash = (SELECT password_hash FROM users WHERE login = $2) WHERE id = $1", r.user.UserID, ownerSetup.GetLogin())
	codes, err := ids.GenerateRecoveryCodes(ctx, r.user)
	require.NoError(t, err)
	claims, err := ids.UserClaims(ctx, r.user.OrgID, r.user.UserID)
	require.NoError(t, err)
	res, err := ids.Login(ctx, claims.Email, ownerPassword, "test")
	require.NoError(t, err)
	token, err := ids.CompleteMFA(ctx, res.MFAToken, identity.MFAProof{RecoveryCode: codes[0]}, "test")
	require.NoError(t, err)
	p, err := ids.AuthenticateSession(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, p.MFAAt, "the sign-in counts as one with a second factor")
	return p
}

// exec runs one statement that sets up a state.
func (r *consoleRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// An MFA rule holds for a console with the recorded factor of this browser
// session, as for the web terminal: a recovery code is none, a TOTP code does
// not meet a passkey-only rule, a passkey meets both. The text of the refusal
// is the one the UI answers with the step-up dialog.
func TestOpenConsoleMFA(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	_, err := s.d.Identity.Setup(t.Context(), identity.SetupInput{Email: ownerSetup.GetEmail(), Login: ownerSetup.GetLogin(),
		Name: ownerSetup.GetName(), Password: ownerPassword, OrganizationName: ownerSetup.GetOrganizationName()}, "test")
	require.NoError(t, err)
	r := newConsoleRig(t, s)
	secret := dbtest.Fixture{}.TOTP(t, r.pool, r.d.Box, r.user.UserID)
	rule := func(strength string) uuid.UUID {
		m, err := r.d.Policy.CreateMFARule(r.ctx, r.user.OrgID, policy.MFARuleInput{Name: strength, Subjects: policy.Subjects{AllUsers: true},
			Selector: policy.Selector{ResourceIDs: []uuid.UUID{r.console}}, MaxAge: time.Minute, Strength: strength})
		require.NoError(t, err)
		return m.ID
	}
	needsMFA := func(why string) {
		t.Helper()
		r.refused(t, connect.CodePermissionDenied, "mfa required", why)
	}
	stepped, recovered := r.user, r.recovered(t)
	r.opens(t, "positive control: no rule")

	either := rule("any")
	needsMFA("no factor")
	require.NoError(t, r.d.Identity.CompleteStepUp(t.Context(), stepped, identity.MFAProof{TOTP: totpAt(t, secret, 0)}))
	r.opens(t, "a TOTP code")
	r.user = recovered
	needsMFA("a recovery code, also beside another session with a factor")
	r.user = stepped
	r.exec(t, "UPDATE mfa_verification SET verified_at = now() - interval '2 minutes'")
	needsMFA("an old factor")
	r.exec(t, "UPDATE mfa_verification SET verified_at = now()")
	r.opens(t, "positive control")

	approval, err := r.d.Policy.CreateCustomPolicy(r.ctx, r.user.OrgID, policy.CustomPolicyInput{Name: "approval", Enabled: true, Cedar: `@obligation("approval")
forbid (principal, action == Werbot::Action::"gcp_console.connect", resource) unless { context.approval_granted };`})
	require.NoError(t, err)
	r.refused(t, connect.CodeNotFound, consoleNotFound, "an approval that no console can ask for")
	r.user = recovered
	r.refused(t, connect.CodeNotFound, consoleNotFound, "a factor alone would not open it")
	r.user = stepped
	require.NoError(t, r.d.Policy.DeleteCustomPolicy(r.ctx, r.user.OrgID, approval.ID))

	rule("webauthn")
	needsMFA("a TOTP code under a passkey-only rule")
	// the record of a passkey step-up (identity.CompleteStepUp)
	r.exec(t, "INSERT INTO mfa_verification (org_id, user_id, binding, method) VALUES ($1, $2, $3, 'webauthn')",
		r.user.OrgID, r.user.UserID, "web:"+r.user.SessionID.String())
	r.opens(t, "a passkey under both rules")
	require.NoError(t, r.d.Policy.DeleteMFARule(r.ctx, r.user.OrgID, either))
	r.opens(t, "a passkey under a passkey-only rule")

	_, err = dbtest.OwnerPool(t, r.pool).Exec(t.Context(), "ALTER TABLE mfa_verification RENAME TO mfa_verification_gone")
	require.NoError(t, err)
	r.refused(t, connect.CodeInternal, "internal error", "a factor that cannot be read")
}

// A console whose resource requires a module does not open, nor does one whose
// requirement cannot be read; the cause is in the log only.
func TestOpenConsoleModuleRequired(t *testing.T) {
	s := newAgentStage(t)
	req := &answerReq{}
	withRequirement(t, s, req, s.pg(t))
	var logs bytes.Buffer
	s.stage4.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	r := newConsoleRig(t, s.stage4)
	const text = "a required module cannot apply to a console: failed precondition"

	r.opens(t, "positive control: a module without a requirement")
	assert.Equal(t, sdk.RequirementQuery{OrgID: r.user.OrgID, ResourceID: r.console, UserID: &r.user.UserID}, *req.last.Load())
	req.set(sdk.Requirement{Required: true})
	r.refused(t, connect.CodeFailedPrecondition, text, "a required module")
	bound := r.user
	r.user = r.browser(t, bound.OrgID, dbtest.User(t, r.pool, bound.OrgID, "member"))
	r.refused(t, connect.CodeNotFound, consoleNotFound, "a required module does not show without access")
	r.user = bound
	req.set(sdk.Requirement{})
	r.opens(t, "positive control")
	req.err.Store(new(errors.New("requirement backend")))
	r.refused(t, connect.CodeFailedPrecondition, text, "a requirement that cannot be read")
	assert.Contains(t, logs.String(), "requirement backend")
}
