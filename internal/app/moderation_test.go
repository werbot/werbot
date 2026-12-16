package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// canModerateCall is what a fake moderation.can_moderate handler got.
type canModerateCall struct {
	gw  sdk.GatewayCaller
	req map[string]string
}

// moderationHost is the initialized module host of a fake module moderation
// whose moderation.can_moderate records its calls and answers with answer;
// licensed grants moderated_sessions.
func moderationHost(t *testing.T, licensed bool, calls *[]canModerateCall, answer func() ([]byte, error)) *hostmodules.Host {
	t.Helper()
	mod := sdk.Module{Name: "moderation", Features: []sdk.Feature{sdk.FeatureModeratedSessions}, Init: func(_ context.Context, h sdk.Host) error {
		h.HandleGatewayCall("moderation.can_moderate", func(_ context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error) {
			c := canModerateCall{gw: gw}
			require.NoError(t, json.Unmarshal(req, &c.req))
			*calls = append(*calls, c)
			return answer()
		})
		return nil
	}}
	h := hostmodules.New(hostmodules.Config{Metrics: metrics.NewRegistry(), Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		Mutating: map[string]bool{}, Grant: func(string) (bool, bool) { return licensed, licensed },
		Subscribe: func(string, string, func(context.Context, string)) {}}, []sdk.Module{mod})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	return h
}

// TestModerationCheckAdapter: the check calls moderation.can_moderate as the
// organization (no pool, no instance) with the session and the user, and
// returns its answer. Without the call (no module host, no module) or its
// license, and on Unimplemented or PermissionDenied, the session is not
// moderated; any other failure, a bad answer included, is ErrUnavailable.
func TestModerationCheckAdapter(t *testing.T) {
	org, sess, user := uuid.New(), uuid.New(), uuid.New()
	var calls []canModerateCall
	var answer func() ([]byte, error)
	check := moderationCheck(&services{modules: moderationHost(t, true, &calls, func() ([]byte, error) { return answer() })})
	answers := func(out string, err error) { answer = func() ([]byte, error) { return []byte(out), err } }

	answers(`{"moderated":true,"allowed":true}`, nil)
	moderated, allowed, err := check(t.Context(), org, sess, user)
	require.NoError(t, err)
	assert.True(t, moderated)
	assert.True(t, allowed)
	assert.Equal(t, []canModerateCall{{gw: sdk.GatewayCaller{OrgID: org}, req: map[string]string{"session_id": sess.String(), "user_id": user.String()}}}, calls)

	answers(`{"moderated":true,"allowed":false}`, nil)
	moderated, allowed, err = check(t.Context(), org, sess, user)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, []bool{moderated, allowed})

	for name, err := range map[string]error{
		"unimplemented":     connect.NewError(connect.CodeUnimplemented, errors.New("no")),
		"permission denied": connect.NewError(connect.CodePermissionDenied, errors.New("no")),
	} {
		answers("", err)
		moderated, allowed, err := check(t.Context(), org, sess, user)
		require.NoError(t, err, name)
		assert.Equal(t, []bool{false, false}, []bool{moderated, allowed}, name)
	}
	for name, c := range map[string]struct {
		out string
		err error
	}{
		"internal":    {"", connect.NewError(connect.CodeInternal, errors.New("boom"))},
		"plain error": {"", errors.New("boom")},
		"bad answer":  {"{", nil},
	} {
		answers(c.out, c.err)
		moderated, allowed, err := check(t.Context(), org, sess, user)
		require.ErrorIs(t, err, apperr.ErrUnavailable, name)
		require.ErrorContains(t, err, "moderation unavailable, try again later", name)
		assert.Equal(t, []bool{false, false}, []bool{moderated, allowed}, name)
	}

	var unlicensed []canModerateCall
	for name, h := range map[string]*hostmodules.Host{
		"no module host": nil,
		"no module":      hostmodules.New(hostmodules.Config{Metrics: metrics.NewRegistry(), Mutating: map[string]bool{}}, nil),
		"unlicensed":     moderationHost(t, false, &unlicensed, func() ([]byte, error) { return []byte(`{"moderated":true,"allowed":true}`), nil }),
	} {
		moderated, allowed, err := moderationCheck(&services{modules: h})(t.Context(), org, sess, user)
		require.NoError(t, err, name)
		assert.Equal(t, []bool{false, false}, []bool{moderated, allowed}, name)
	}
	assert.Empty(t, unlicensed, "an unlicensed module never runs")
}

// TestModerateRequiresFreshMFA: a browser session that passed its factor 6
// min ago is refused "mfa required" before ModerateSession runs (no check,
// no ticket); 1 min ago the handler answers (no moderation module: not
// moderated). A run token is refused "not allowed for agent tokens".
func TestModerateRequiresFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	enrollTOTP(t, newMFAClients(r.web, r.base))
	mfaAgo := func(d string) {
		_, err := r.pool.Exec(ctx, "UPDATE user_session SET mfa_at = now() - $1::interval", d)
		require.NoError(t, err)
	}
	sessions := werbotv1connect.NewSessionServiceClient(r.web, r.base)
	req := &werbotv1.ModerateSessionRequest{Id: uuid.NewString()}

	mfaAgo("1 minute")
	_, err := sessions.ModerateSession(ctx, connect.NewRequest(req))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "positive control: the handler answers")
	assert.ErrorContains(t, err, "session is not moderated")

	mfaAgo("6 minutes")
	_, err = sessions.ModerateSession(ctx, connect.NewRequest(req))
	assertDenied(t, err, "mfa required", "6 min after the factor")
	var n int
	require.NoError(t, r.pool.QueryRow(ctx, "SELECT count(*) FROM stream_ticket").Scan(&n))
	assert.Zero(t, n, "no ticket")

	_, err = werbotv1connect.NewSessionServiceClient(http.DefaultClient, r.base).ModerateSession(ctx, withBearer(req, r.runToken(t, "claude")))
	assertDenied(t, err, "not allowed for agent tokens", "run token")
}
