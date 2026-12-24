package access_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSupportHidesCommandText: in ListRequests and GetRequest support reads the command,
// the steps and the explanation only of its own requests; the mark text_hidden says that
// there was one. An admin of the customer reads all of them without a mark.
func TestSupportHidesCommandText(t *testing.T) {
	e := newSupportEnv(t)
	const text = "mysql -pSECRET"
	insert := func(user uuid.UUID, kind, command, explanation string) string {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO approval (org_id, kind, requester_user_id, resource_id, command, explanation, classes, reason, status, expires_at)
			VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), '{secrets}', 'deploy', 'pending', now() + interval '5 minutes') RETURNING id`,
			e.f.OrgID, kind, user, e.f.ResourceID, command, explanation).Scan(&id))
		return id.String()
	}
	plan := func(user uuid.UUID) string {
		id := insert(user, "plan", "", "")
		_, err := e.pool.Exec(bg, `INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
			SELECT $1, i, $2, $3, $4, sha256('x'), '{write}', 'approval' FROM generate_series(0, 1) i`, id, e.f.OrgID, e.f.ResourceID, text)
		require.NoError(t, err)
		return id
	}
	foreign := map[string]string{"command": insert(e.f.MemberID, "command", text, ""), "explanation": insert(e.f.MemberID, "command", "", text),
		"steps": plan(e.f.MemberID)}
	own := map[string]string{"command": insert(e.support, "command", text, text), "steps": plan(e.support)}
	none := e.access(t, e.f.MemberID).ID.String()

	support := e.as(e.support)
	require.NoError(t, e.pool.QueryRow(bg, "SELECT support_request_id FROM membership WHERE user_id = $1", e.support).Scan(&support.SupportRequestID))
	h := access.NewAccessRequestHandler(e.svc)
	read := func(p principal.Principal) map[string]*werbotv1.AccessRequest {
		t.Helper()
		ctx, out := principal.With(bg, p), map[string]*werbotv1.AccessRequest{}
		list, err := h.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{Scope: werbotv1.RequestScope_REQUEST_SCOPE_ALL}))
		require.NoError(t, err)
		for _, r := range list.Msg.GetRequests() {
			one, err := h.GetRequest(ctx, connect.NewRequest(&werbotv1.GetRequestRequest{Id: r.GetId()}))
			require.NoError(t, err)
			assert.True(t, proto.Equal(r, one.Msg.GetRequest()), "GetRequest shows what ListRequests shows")
			r.CanDecide = false // support never decides
			out[r.GetId()] = r
		}
		require.Len(t, out, 6)
		return out
	}
	all, seen := read(e.f.Principal(e.f.AdminID)), read(support)
	for _, r := range all {
		assert.False(t, r.GetTextHidden())
	}
	assert.Equal(t, text, all[foreign["command"]].GetCommand(), "control")
	assert.Equal(t, text, all[foreign["explanation"]].GetExplanation(), "control")
	require.Len(t, all[foreign["steps"]].GetSteps(), 2, "control")

	for field, id := range foreign {
		want := all[id]
		want.Command, want.Explanation, want.TextHidden = "", "", true
		for _, st := range want.GetSteps() {
			assert.Equal(t, text, st.GetText(), "control")
			st.Text = ""
		}
		assert.True(t, proto.Equal(want, seen[id]), "%s: only the text is gone\nwant %v\ngot  %v", field, want, seen[id])
	}
	for _, id := range []string{own["command"], own["steps"], none} {
		assert.True(t, proto.Equal(all[id], seen[id]), "own or without a text\nwant %v\ngot  %v", all[id], seen[id])
	}
}
