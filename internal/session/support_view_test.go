package session_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// TestSupportHidesCommandText: in ListSessions and GetSession support reads the command
// only of its own sessions of the present access; the mark text_hidden says that there
// was one. An admin of the customer reads all of them without that mark, and learns
// from support_request_id which ones are of support.
func TestSupportHidesCommandText(t *testing.T) {
	e := newRecEnv(t)
	dbtest.Unchanged(t, e.pool, dbtest.NewFullTenant(t, e.pool, "b").ID)
	earlier, user, before, _ := supportSession(t, e)
	dbtest.EndSupport(t, e.pool, before)
	request := dbtest.AskSupport(t, e.pool, before)
	dbtest.GrantSupport(t, e.pool, request)
	own, plain, former := e.f.StartSession(t, e.pool, user), e.f.StartSession(t, e.pool, e.f.MemberID), e.f.StartSession(t, e.pool, user)
	const text = "mysql -pSECRET"
	set := func(sql string, args ...any) {
		t.Helper()
		_, err := e.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	set("UPDATE session SET kind = 'exec', command = $1, classes = '{secrets}', paths = '{/etc/shadow}' WHERE id <> $2", text, plain)
	set("UPDATE session SET support_request_id = $2 WHERE id = $1", own, request)

	support := principal.Principal{UserID: user, OrgID: e.f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}
	h := session.NewSessionHandler(session.New(e.pool), nil)
	read := func(p principal.Principal) map[string]*werbotv1.Session {
		t.Helper()
		ctx, out := principal.With(t.Context(), p), map[string]*werbotv1.Session{}
		list, err := h.ListSessions(ctx, connect.NewRequest(&werbotv1.ListSessionsRequest{}))
		require.NoError(t, err)
		for _, s := range list.Msg.GetSessions() {
			one, err := h.GetSession(ctx, connect.NewRequest(&werbotv1.SessionServiceGetSessionRequest{Id: s.GetId()}))
			require.NoError(t, err)
			assert.True(t, proto.Equal(s, one.Msg.GetSession()), "GetSession shows what ListSessions shows")
			out[s.GetId()] = s
		}
		require.Len(t, out, 5)
		return out
	}
	all, seen := read(e.f.Principal(e.f.AdminID)), read(support)
	for name, c := range map[string]struct {
		id      uuid.UUID
		request string // the mark for the customer
		hidden  bool
	}{
		"own":                                 {own, request.String(), false},
		"own, of an earlier access":           {earlier, before.String(), true},
		"own, from before as a member":        {former, "", true},
		"of a member":                         {e.sid, "", true},
		"of a member, a terminal without one": {plain, "", false},
	} {
		want, got := all[c.id.String()], seen[c.id.String()]
		assert.Equal(t, c.request, want.GetSupportRequestId(), name)
		assert.False(t, want.GetTextHidden(), name)
		if c.id != plain {
			assert.Equal(t, text, want.GetCommand(), "control: %s", name)
		}
		if c.hidden {
			want.Command, want.TextHidden = "", true
		}
		assert.True(t, proto.Equal(want, got), "%s: only the command is gone\nwant %v\ngot  %v", name, want, got)
	}
}

// TestSupportHidesCommandOfChild: a session inside another one, as a cluster command is,
// has its command emptied for support in the list of its parent and on its own page.
func TestSupportHidesCommandOfChild(t *testing.T) {
	e := newRecEnv(t)
	const text = "mysql -pSECRET"
	child := e.f.StartSession(t, e.pool, e.f.MemberID)
	_, err := e.sys.Exec(t.Context(), "UPDATE session SET kind = 'exec', command = $2, parent_id = $3 WHERE id = $1", child, text, e.sid)
	require.NoError(t, err)
	_, user, request, _ := supportSession(t, e)

	h := session.NewSessionHandler(session.New(e.pool), nil)
	for name, c := range map[string]struct {
		p       principal.Principal
		command string
		hidden  bool
	}{
		"an admin of the customer": {e.f.Principal(e.f.AdminID), text, false},
		"support":                  {principal.Principal{UserID: user, OrgID: e.f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}, "", true},
	} {
		ctx := principal.With(t.Context(), c.p)
		list, err := h.ListSessions(ctx, connect.NewRequest(&werbotv1.ListSessionsRequest{ParentId: e.sid.String()}))
		require.NoError(t, err)
		require.Len(t, list.Msg.GetSessions(), 1, name)
		one, err := h.GetSession(ctx, connect.NewRequest(&werbotv1.SessionServiceGetSessionRequest{Id: child.String()}))
		require.NoError(t, err)
		for _, s := range []*werbotv1.Session{list.Msg.GetSessions()[0], one.Msg.GetSession()} {
			assert.Equal(t, child.String(), s.GetId(), name)
			assert.Equal(t, e.sid.String(), s.GetParentId(), name)
			assert.Equal(t, c.command, s.GetCommand(), name)
			assert.Equal(t, c.hidden, s.GetTextHidden(), name)
		}
	}
}
