package session_test

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// endUnknown is the mark of session id of A, which its page and the modules have alike.
func (e termEnv) endUnknown(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	s, err := e.svc.GetSession(t.Context(), e.a.Principal(e.a.OwnerID), id)
	require.NoError(t, err)
	info, err := e.svc.Info(t.Context(), e.a.OrgID, id)
	require.NoError(t, err)
	require.Equal(t, s.EndUnknown, info.EndUnknown)
	return s.EndUnknown
}

// TestEndUnknown: a recorded session has the mark once its gateway is back without it, not
// while the gateway is silent and may still run it, and not after the end arrived.
func TestEndUnknown(t *testing.T) {
	e := newTermEnv(t)
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour'")
	e.recorded(t, e.mine)
	assert.False(t, e.endUnknown(t, e.mine), "it runs")
	e.lose(t)
	assert.False(t, e.endUnknown(t, e.mine), "it may run on the silent gateway")
	e.settle(t, e.mine)
	assert.False(t, e.endUnknown(t, e.mine), "it runs again")
	e.settle(t, e.foreign)
	require.Equal(t, "gateway_lost", e.state(t, e.mine))
	assert.True(t, e.endUnknown(t, e.mine), "the gateway does not run it any more")
	require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.mine, "closed", nil, nil))
	assert.False(t, e.endUnknown(t, e.mine), "the end came later")

	unkept := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.recorded(t, unkept)
	require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, unkept, "recording_unavailable", nil, nil))
	assert.True(t, e.endUnknown(t, unkept), "the gateway could not keep the recording")

	e.lose(t)
	assert.True(t, e.endUnknown(t, unkept), "whatever became of the gateway")
	require.Equal(t, "lost", e.state(t, e.foreign))
	e.exec(t, "DELETE FROM gateway_instance WHERE id = $1", e.a.InstanceID)
	assert.True(t, e.endUnknown(t, e.foreign), "the silent gateway was deleted")
}

// TestEndUnknownWithoutRecording: nothing of the recording arrived. A kind that is always
// recorded has the mark, whatever its format; one that is not recorded has none. Without
// the resource only a stored recording tells.
func TestEndUnknownWithoutRecording(t *testing.T) {
	e := newTermEnv(t)
	lost := func(typ, set string) uuid.UUID {
		id := e.a.StartSession(t, e.pool, e.a.MemberID)
		e.exec(t, "WITH r AS (INSERT INTO resource (org_id, name, type, category, config) VALUES ($1, $2, $3, 'servers', '{}') RETURNING id) "+
			"UPDATE session SET ended_at = now(), end_reason = 'gateway_lost', resource_id = (SELECT id FROM r) WHERE id = $2::uuid", e.a.OrgID, id, typ)
		e.exec(t, "UPDATE session SET "+set+" WHERE id = $1", id)
		return id
	}
	queries := lost("postgres", "kind = 'stream'")
	assert.True(t, e.endUnknown(t, queries), "a query log")
	e.exec(t, "INSERT INTO recording (session_id, org_id, store, format) VALUES ($1, $2, 'fs', 'querylog')", queries, e.a.OrgID)
	assert.True(t, e.endUnknown(t, queries), "a query log that began")
	assert.True(t, e.endUnknown(t, lost("ssh", "kind = 'terminal'")))
	assert.True(t, e.endUnknown(t, lost("ssh", "kind = 'stream', parent_id = '"+e.mine.String()+"'")), "a child is always recorded")
	assert.False(t, e.endUnknown(t, lost("ssh", "kind = 'stream'")), "a port forward")
	deleted := lost("ssh", "resource_id = NULL")
	assert.False(t, e.endUnknown(t, deleted), "nothing tells that it was recorded")
	e.recorded(t, deleted)
	assert.True(t, e.endUnknown(t, deleted), "its recording is stored, its resource is deleted")
	assert.True(t, e.endUnknown(t, lost("ssh", "end_reason = 'recording_unavailable'")), "nothing could be kept")
	assert.False(t, e.endUnknown(t, lost("ssh", "kind = 'stream', end_reason = 'recording_unavailable'")), "not recorded")
	for _, reason := range []string{"error", "module_unavailable", "closed", "gateway_removed"} {
		assert.False(t, e.endUnknown(t, lost("ssh", "end_reason = '"+reason+"'")), reason)
	}
}

// TestEndUnknownAnswers: the mark is in every answer about a recording and leaves the
// integrity check as it is.
func TestEndUnknownAnswers(t *testing.T) {
	e, _ := finishedEnv(t)
	c := rpcClient(t, e, map[string]principal.Principal{"member": e.f.Principal(e.f.MemberID)})
	for _, reason := range []string{"", "gateway_lost", "closed", "recording_unavailable"} {
		want := reason == "gateway_lost" || reason == "recording_unavailable"
		_, err := e.sys.Exec(t.Context(), "UPDATE session SET ended_at = CASE WHEN $2 <> '' THEN now() END, end_reason = nullif($2, '') WHERE id = $1", e.sid, reason)
		require.NoError(t, err)
		got, err := c.GetSession(t.Context(), as("member", &werbotv1.SessionServiceGetSessionRequest{Id: e.sid.String()}))
		require.NoError(t, err)
		assert.Equal(t, want, got.Msg.GetSession().GetRecording().GetEndUnknown())
		v, err := c.VerifyRecording(t.Context(), as("member", &werbotv1.VerifyRecordingRequest{SessionId: e.sid.String()}))
		require.NoError(t, err)
		assert.Equal(t, want, v.Msg.GetEndUnknown())
		assert.True(t, v.Msg.GetVerified())
		w := e.replay(t, e.as(e.f.MemberID), castPath(e.sid))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, strconv.FormatBool(want), w.Header().Get("X-Werbot-Recording-End-Unknown"))
		assert.Equal(t, "true", w.Header().Get(verifiedHeader))
	}
}
