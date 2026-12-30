package gateway

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// The answer names the CLI session of an app session or none; an id that does
// not parse refuses the session, since a lock on it could not hold.
func TestTunnelAppSessionCLISession(t *testing.T) {
	f := &appsTunnel{check: &gatewayv1.CheckAppSessionResponse{SessionId: uuid.NewString(), ResourceId: uuid.NewString(),
		ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)), User: &gatewayv1.AuthenticateUserResponse{UserId: testUserID.String()}}}
	c := newAgentTunnel(t, f)
	check := func() (AppSession, error) {
		return c.CheckAppSession(t.Context(), [32]byte{1}, netip.MustParseAddr("203.0.113.7"))
	}

	s, err := check()
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, s.CLISessionID, "a browser session, or a server that does not name it")
	cli := uuid.New()
	f.check.CliSessionId = cli.String()
	s, err = check()
	require.NoError(t, err)
	assert.Equal(t, cli, s.CLISessionID)
	f.check.CliSessionId = "no-id"
	_, err = check()
	require.ErrorIs(t, err, errAppAnswer)
}

// A lock on a CLI session ends the http sessions opened with its tokens and
// refuses new ones; those of another CLI session and of a browser go on.
func TestAppSessionCLISessionLock(t *testing.T) {
	e := newHTTPEnv(t)
	startSweeper(t, e.p)
	locked, other := uuid.New(), uuid.New()
	open := func(cli uuid.UUID) (*Session, error) {
		e.ctl.am.Lock()
		e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
			return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.webID, CLISessionID: cli}, nil
		}
		e.ctl.am.Unlock()
		return e.p.Open(t.Context(), e.req("web"))
	}
	serve := func(cli uuid.UUID) *Session {
		t.Helper()
		s, err := open(cli)
		require.NoError(t, err)
		e.run(t, s)
		return s
	}
	a, b, browser := serve(locked), serve(other), serve(uuid.Nil)
	e.f.setPolicy(compileV(t, e.m, "locked", fmt.Sprintf(`permit (principal == Werbot::User::"u1", action, resource);
forbid (principal, action, resource) when { context.cli_session_id == %q };`, locked.String()), res{"rweb", "web", "webapp"}))
	e.ended(t, a.ID, "access_revoked")
	e.stillRunning(t, b.ID)
	e.stillRunning(t, browser.ID)
	_, err := open(locked)
	require.ErrorIs(t, err, ErrDenied)
	serve(other)
}
