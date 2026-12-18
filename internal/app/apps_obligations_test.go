package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// A site's own approval obligation and a plain forbid, as custom policies.
const (
	siteApprovalCedar = `@obligation("approval")
forbid (principal, action == Werbot::Action::"site.connect", resource)
unless { context.approval_granted };`
	siteForbidCedar = `forbid (principal, action == Werbot::Action::"site.connect", resource);`
)

// OpenApp lets through only a denial that a fresh second factor alone lifts
// (the gateway then decides it with the factor of the login): a denial
// that also needs another obligation, one that needs only another, and a
// plain forbid stay NotFound and issue no login code.
func TestOpenAppObligations(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: a.site.String()})
	c := s.appClient(t, map[string]principal.Principal{
		"a": {UserID: a.uid, OrgID: a.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: a.session}})
	codes := func() (n int) {
		require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_login_code").Scan(&n))
		return n
	}
	open := func() connect.Code {
		_, code := openApp(c, "a", a.site.String())
		return code
	}
	custom := func(name, cedar string) uuid.UUID {
		p, err := s.d.Policy.CreateCustomPolicy(a.ctx, a.org, policy.CustomPolicyInput{Name: name, Cedar: cedar, Enabled: true})
		require.NoError(t, err)
		return p.ID
	}

	mfa, err := s.d.Policy.CreateMFARule(a.ctx, a.org, policy.MFARuleInput{Name: "site-mfa", Subjects: policy.Subjects{AllUsers: true},
		Selector: policy.Selector{ResourceIDs: []uuid.UUID{a.site}}, MaxAge: time.Minute, Strength: "any"})
	require.NoError(t, err)
	require.Zero(t, open(), "positive control: only a fresh factor is missing")
	require.Equal(t, 1, codes())

	approval := custom("site-approval", siteApprovalCedar)
	assert.Equal(t, connect.CodeNotFound, open(), "mfa and approval")
	require.NoError(t, s.d.Policy.DeleteMFARule(a.ctx, a.org, mfa.ID))
	assert.Equal(t, connect.CodeNotFound, open(), "approval only")
	require.NoError(t, s.d.Policy.DeleteCustomPolicy(a.ctx, a.org, approval))
	require.Zero(t, open(), "positive control: no rule left")
	custom("site-forbid", siteForbidCedar)
	assert.Equal(t, connect.CodeNotFound, open(), "a plain forbid")
	assert.Equal(t, 2, codes(), "no code for a denial")
}
