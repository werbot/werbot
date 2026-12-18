package session

import (
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// httpStart is an http session of the app session's user on its resource,
// served by InstanceID of its pool.
func (e appEnv) httpStart(s AppSession) Start {
	return Start{OrgID: e.f.OrgID, UserID: s.UserID, ResourceID: s.ResourceID, GatewayID: e.f.GatewayID, InstanceID: e.f.InstanceID,
		ClientIP: netip.MustParseAddr("203.0.113.7"), Kind: "http", Target: "grafana.apps.example.test", Front: "https",
		Transport: "internal", AppSessionID: &s.ID, AgentRunID: s.AgentRunID}
}

// Start links an http session to its live app session of the same user,
// resource and pool and audits its front; any other app session is
// PermissionDenied and opens no session.
func TestStartAppSession(t *testing.T) {
	e := newAppEnv(t)
	s, _ := e.login(t)

	id, err := e.svc.Start(t.Context(), e.httpStart(s))
	require.NoError(t, err)
	var linked uuid.UUID
	var kind, front string
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT app_session_id, kind, front FROM session WHERE id = $1", id).
		Scan(&linked, &kind, &front))
	assert.Equal(t, s.ID, linked)
	assert.Equal(t, "http", kind)
	assert.Equal(t, "https", front)
	var data map[string]any
	require.NoError(t, e.pool.QueryRow(t.Context(),
		"SELECT data FROM audit_event WHERE action = 'session.start' AND data->>'session_id' = $1", id.String()).Scan(&data))
	assert.Equal(t, "https", data["front"])

	cli := e.cliSession(t, e.f.MemberID)
	expired, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("expired"),
		TokenSubject{UserID: e.f.MemberID, CLISessionID: cli, Expiry: time.Now().Add(-time.Minute)})
	require.NoError(t, err)

	refused := map[string]Start{"expired": e.httpStart(expired)}
	other := e.httpStart(s)
	other.UserID = e.f.OtherMemberID
	refused["another user"] = other
	other = e.httpStart(s)
	other.ResourceID = e.f.ResourceID
	refused["another resource"] = other
	other = e.httpStart(s)
	other.GatewayID, other.InstanceID = e.f.OtherGatewayID, e.f.OtherInstanceID
	refused["another pool"] = other
	other = e.httpStart(s)
	other.AppSessionID = new(uuid.New())
	refused["unknown"] = other
	other = e.httpStart(s)
	other.AgentRunID = new(uuid.New())
	refused["another agent run"] = other
	for name, p := range refused {
		_, err := e.svc.Start(t.Context(), p)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
	}

	require.NoError(t, e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, id, "logout", nil, nil))
	_, err = e.svc.Start(t.Context(), e.httpStart(s))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a revoked app session")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM session WHERE app_session_id IS NOT NULL"), "a refusal opens no session")
}

// An http session or one from the https front always names its app
// session, and only an http session names one: Start refuses any other
// combination as InvalidArgument and opens no session.
func TestStartAppSessionRequired(t *testing.T) {
	e := newAppEnv(t)
	s, _ := e.login(t)
	refused := map[string]func(*Start){
		"http without an app session":  func(p *Start) { p.AppSessionID, p.Front = nil, "web" },
		"https without an app session": func(p *Start) { p.AppSessionID, p.Kind = nil, "stream" },
		"an app session on a stream":   func(p *Start) { p.Kind, p.Front = "stream", "ssh" },
		"an https stream":              func(p *Start) { p.Kind = "stream" },
	}
	for name, edit := range refused {
		p := e.httpStart(s)
		edit(&p)
		_, err := e.svc.Start(t.Context(), p)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	assert.Zero(t, e.count(t, "SELECT count(*) FROM session"), "no session opened")
	_, err := e.svc.Start(t.Context(), e.httpStart(s))
	require.NoError(t, err, "positive control: an http session with its app session")
}
