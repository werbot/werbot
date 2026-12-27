package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// post calls procedure with a JSON body: the status and what the answer says is not delivered.
func post(t *testing.T, hc *http.Client, api, procedure, body string) (status int, undelivered []string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api+procedure, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	return res.StatusCode, res.Header.Values("Werbot-Not-Delivered")
}

// TestRevokeAnswersNotDelivered: a held server stores the end of an access and says that
// the gateways outside do not know of it. It says so neither for what reads, nor with a
// refusal, nor once it acts. The gateway gets the change with the first snapshot after
// the release.
func TestRevokeAnswersNotDelivered(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	api, _, stop := usualServer(t, pool)
	hc := ownerOf(t, api)
	gw := enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, api), joinToken(t, hc, api))
	var org, owner uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT org_id, user_id FROM membership").Scan(&org, &owner))
	leaves, stays := dbtest.User(t, pool, org, principal.RoleMember), dbtest.User(t, pool, org, principal.RoleMember)
	other := dbtest.Seed(t, pool)
	snap, _ := openStream(t, gw.client)
	require.True(t, hasMember(snap, leaves))
	require.True(t, hasMember(snap, stays))
	const list, lock, unlock = werbotv1connect.LockServiceListLocksProcedure, werbotv1connect.LockServiceCreateLockProcedure, werbotv1connect.LockServiceDeleteLockProcedure
	lockOf := func(user uuid.UUID) string {
		return `{"target_type": "user", "target_id": "` + user.String() + `", "reason": "left"}`
	}
	status, undelivered := post(t, hc, api, lock, lockOf(stays))
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, undelivered, "the server acts")
	gw.closeTransport()
	stop()
	rowsOfOther := func() map[string]int {
		rows := dbtest.Rows(t, pool, other.OrgID)
		delete(rows, "river_job orglife.reseal") // each start of a server may add one
		return rows
	}
	before := rowsOfOther()

	s := startHeld(t, pool, nil, nil)
	_, err := werbotv1connect.NewAuthServiceClient(hc, s.api).Login(t.Context(), connect.NewRequest(
		&werbotv1.LoginRequest{Email: "owner@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	served := dbtest.Fixture{OrgID: org, GatewayID: dbtest.Gateway(t, pool, org, "far"), ResourceID: dbtest.Resource(t, pool, org, "srv", nil)}
	served.InstanceID = dbtest.Instance(t, pool, org, served.GatewayID)
	own := served.StartSession(t, pool, owner)
	agent := dbtest.Agent(t, pool, org, owner, "helper")
	run := dbtest.AgentRun(t, pool, org, agent, 10, 1)
	_, err = sys.Exec(t.Context(), "UPDATE agent_run SET cli_session_id = $2 WHERE id = $1", run, served.MCPSession(t, pool, owner, agent))
	require.NoError(t, err)
	for _, c := range []struct{ procedure, body, stored string }{
		{lock, lockOf(leaves), "SELECT count(*) = 1 FROM lock WHERE target_id = '" + leaves.String() + "'"},
		{werbotv1connect.MemberServiceRemoveMemberProcedure, `{"user_id": "` + leaves.String() + `"}`, "SELECT count(*) = 0 FROM membership WHERE disabled_at IS NULL AND user_id = '" + leaves.String() + "'"},
		{werbotv1connect.SessionServiceTerminateSessionProcedure, `{"id": "` + own.String() + `", "reason": "over"}`, "SELECT terminate_requested_at IS NOT NULL FROM session WHERE id = '" + own.String() + "'"},
		{werbotv1connect.ProfileServiceChangePasswordProcedure, `{"current_password": "` + ownerPassword + `", "new_password": "another long passphrase 7"}`,
			"SELECT status = 'ended' FROM agent_run WHERE id = '" + run.String() + "'"},
	} {
		status, undelivered = post(t, hc, s.api, c.procedure, c.body)
		assert.Equal(t, http.StatusOK, status, c.procedure)
		assert.Equal(t, []string{"gateways"}, undelivered, c.procedure)
		var stored bool
		require.NoError(t, sys.QueryRow(t.Context(), c.stored).Scan(&stored))
		assert.True(t, stored, c.procedure)
	}
	for _, c := range []struct {
		procedure, body string
		status          int
	}{
		{list, `{}`, http.StatusOK},
		{unlock, `{"id": "` + uuid.NewString() + `"}`, http.StatusNotFound},
		{lock, `{"target_type": "nothing"}`, http.StatusBadRequest},
		{werbotv1connect.ProfileServiceGetProfileProcedure, `{}`, http.StatusOK},
	} {
		status, undelivered = post(t, hc, s.api, c.procedure, c.body)
		assert.Equal(t, c.status, status, c.procedure)
		assert.Empty(t, undelivered, c.procedure)
	}
	status, undelivered = post(t, http.DefaultClient, s.api, lock, lockOf(stays))
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Empty(t, undelivered)
	assert.Equal(t, before, rowsOfOther(), "the other organization")

	s.release()
	c := gw.at(t, s.cfg.GatewayAddr)
	require.Eventually(t, func() bool { return connect.CodeOf(lookUpUser(t, c)) == connect.CodeNotFound }, 10*time.Second, 50*time.Millisecond)
	snap, _ = openStream(t, c)
	assert.False(t, hasMember(snap, leaves), "the first snapshot has the change")
	assert.True(t, hasMember(snap, stays), "control")
	status, undelivered = post(t, hc, s.api, lock, lockOf(owner))
	assert.Equal(t, http.StatusOK, status)
	assert.Empty(t, undelivered)
}

// A refusal of a gRPC client comes with the status 200, so only the answers of the
// Connect protocol, which the web interface speaks, say it.
func TestWarnUndeliveredProtocols(t *testing.T) {
	h := (&services{hold: newHold(nil)}).warnUndelivered(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Refuse") != "" {
			w.WriteHeader(http.StatusForbidden)
		}
		_, _ = w.Write([]byte("x"))
	}))
	says := func(contentType, refuse string) string {
		r := httptest.NewRequest(http.MethodPost, werbotv1connect.LockServiceCreateLockProcedure, http.NoBody)
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Refuse", refuse)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result().Header.Get("Werbot-Not-Delivered")
	}
	for _, contentType := range []string{"application/proto", "application/json"} {
		assert.Equal(t, "gateways", says(contentType, ""), contentType)
		assert.Empty(t, says(contentType, "yes"), contentType)
	}
	for _, contentType := range []string{"application/grpc", "application/grpc+proto", "application/grpc-web+proto"} {
		assert.Empty(t, says(contentType, ""), contentType)
	}
}

// TestFeaturesOfHeldServer: the built server says that it is stopped, to an instance
// admin why, and that it acts after the confirmation. A server that cannot read the
// cluster number says so while it acts.
func TestFeaturesOfHeldServer(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	api, _, stop := usualServer(t, pool)
	hc := ownerOf(t, api)
	outbound := func(api string) *werbotv1.Outbound {
		t.Helper()
		res, err := werbotv1connect.NewSystemServiceClient(hc, api).GetFeatures(t.Context(), connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
		require.NoError(t, err)
		return res.Msg.GetOutbound()
	}
	signedInAt := func(api string) {
		t.Helper()
		_, err := werbotv1connect.NewAuthServiceClient(hc, api).Login(t.Context(), connect.NewRequest(
			&werbotv1.LoginRequest{Email: "owner@example.com", Password: ownerPassword}))
		require.NoError(t, err)
	}
	require.False(t, outbound(api).GetStopped())
	stop()

	confirmFor(t, sys, "localhost:8080")
	s := startMarked(t, dbURL, otherPublicURL, nil)
	signedInAt(s.api)
	o := outbound(s.api)
	require.True(t, o.GetStopped())
	in := o.GetInstallation()
	assert.Equal(t, "changed", in.GetReason())
	assert.True(t, in.GetUnconfirmed())
	assert.Equal(t, []string{"address"}, in.GetChanged())
	assert.Equal(t, "copy.example.test", in.GetAddress())
	assert.Equal(t, "localhost:8080", in.GetConfirmedAddress())
	assert.WithinDuration(t, time.Now(), in.GetStoppedSince().AsTime(), time.Minute)

	off := startMarked(t, dbURL, otherPublicURL, map[string]string{"WERBOT_OUTBOUND": "off"})
	signedInAt(off.api)
	in = outbound(off.api).GetInstallation()
	assert.Equal(t, "switched_off", in.GetReason())
	assert.True(t, in.GetUnconfirmed())
	since := in.GetStoppedSince()

	confirmFor(t, sys, "copy.example.test")
	require.Eventually(t, func() bool { return !outbound(s.api).GetStopped() }, heldPoll+3*time.Second, 100*time.Millisecond)
	in = outbound(s.api).GetInstallation()
	assert.Empty(t, in.GetReason())
	assert.False(t, in.GetClusterUnchecked())
	require.Eventually(t, func() bool { return !outbound(off.api).GetInstallation().GetUnconfirmed() }, heldPoll+3*time.Second, 100*time.Millisecond, "the command is done")
	in = outbound(off.api).GetInstallation()
	assert.Equal(t, "switched_off", in.GetReason())
	assert.Equal(t, since.AsTime(), in.GetStoppedSince().AsTime())
	off.stop()
	s.stop()

	dbtest.ExecIn(t, pool.Config().ConnConfig.Database, "REVOKE EXECUTE ON FUNCTION pg_control_system() FROM PUBLIC")
	acts := startMarked(t, dbURL, otherPublicURL, nil)
	signedInAt(acts.api)
	o = outbound(acts.api)
	assert.False(t, o.GetStopped())
	assert.True(t, o.GetInstallation().GetClusterUnchecked())
	assert.Equal(t, "copy.example.test", o.GetInstallation().GetAddress())
}
