package session_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

func init() {
	// a type that records its execs as querylog
	connector.Register(connector.Type{Name: "execlog", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"execlog.connect"}, RecordFormat: connector.RecordQuerylog,
		Kinds: []connector.Kind{connector.KindExec}, Recorded: []connector.Kind{connector.KindExec}})
}

// A child is recorded as asciicast, opened by its first chunk, whatever its
// resource type records; the same session without a parent is a querylog.
func TestBeginChildAsciicast(t *testing.T) {
	for name, c := range map[string]struct{ typ, command string }{
		"a querylog type": {"execlog", "ls"},
		"sftp":            {"ssh", connector.SFTPCommand},
	} {
		e := newRecEnv(t)
		e.asExec(t, c.typ, c.command)
		require.NoError(t, e.begin(t))
		format, _, _, ok := e.recording(t)
		require.True(t, ok, name)
		assert.Equal(t, "querylog", format, "positive control: "+name)

		child := e
		child.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
		_, err := e.pool.Exec(t.Context(), "UPDATE session SET kind = 'exec', command = $2, parent_id = $3 WHERE id = $1", child.sid, c.command, e.sid)
		require.NoError(t, err)
		require.NoError(t, child.begin(t))
		_, _, _, ok = child.recording(t)
		assert.False(t, ok, name)

		gz, hashes := makeChunks(t, 1)
		require.NoError(t, child.ingest(t, 0, hashes[0], gz[0]))
		format, _, _, ok = child.recording(t)
		require.True(t, ok)
		assert.Equal(t, "asciicast", format, name)
	}
}

// The parent filter lists the children the caller may see: a member's own, an
// admin's all, never another organization's. Without it the list has the
// parents and the children, each child naming its parent.
func TestListSessionsByParent(t *testing.T) {
	e := newRecEnv(t)
	link := func(user, parent uuid.UUID) uuid.UUID {
		id := e.f.StartSession(t, e.pool, user)
		_, err := e.pool.Exec(t.Context(), "UPDATE session SET parent_id = $2 WHERE id = $1", id, parent)
		require.NoError(t, err)
		return id
	}
	own := link(e.f.MemberID, e.sid)
	foreign := link(e.f.OtherMemberID, e.sid) // never recorded so by Start; the visibility must hold anyway
	otherParent := e.f.StartSession(t, e.pool, e.f.MemberID)
	link(e.f.MemberID, otherParent)

	b := newListEnv(t)
	c := rpcClient(t, e, map[string]principal.Principal{"member": e.f.Principal(e.f.MemberID), "admin": e.f.Principal(e.f.AdminID)})
	list := func(user, parent string) (ids []string, parents map[string]string) {
		t.Helper()
		res, err := c.ListSessions(t.Context(), as(user, &werbotv1.ListSessionsRequest{ParentId: parent}))
		require.NoError(t, err)
		parents = map[string]string{}
		for _, s := range res.Msg.GetSessions() {
			ids = append(ids, s.GetId())
			parents[s.GetId()] = s.GetParentId()
		}
		assert.Equal(t, len(ids), int(res.Msg.GetTotal()))
		return ids, parents
	}

	ids, parents := list("member", e.sid.String())
	assert.Equal(t, []string{own.String()}, ids)
	assert.Equal(t, e.sid.String(), parents[own.String()])
	ids, _ = list("admin", e.sid.String())
	assert.ElementsMatch(t, []string{own.String(), foreign.String()}, ids)
	ids, _ = list("admin", own.String())
	assert.Empty(t, ids, "a session without children")

	ids, parents = list("admin", "")
	assert.Len(t, ids, 5, "without the filter the list has every session")
	assert.Empty(t, parents[e.sid.String()], "a session without a parent names none")

	items, _, err := b.svc.ListSessions(t.Context(), b.b.Principal(b.b.AdminID), session.ListFilter{})
	require.NoError(t, err)
	require.Len(t, items, 1, "positive control: the other organization has a session")
	_, err = b.pool.Exec(t.Context(), "UPDATE session SET parent_id = $2 WHERE id = $1", b.ids[1], b.ids[0])
	require.NoError(t, err)
	items, _, err = b.svc.ListSessions(t.Context(), b.a.Principal(b.a.AdminID), session.ListFilter{ParentID: &b.ids[0]})
	require.NoError(t, err)
	require.Len(t, items, 1)
	items, _, err = b.svc.ListSessions(t.Context(), b.b.Principal(b.b.AdminID), session.ListFilter{ParentID: &b.ids[0]})
	require.NoError(t, err)
	assert.Empty(t, items, "the parent of another organization")
}
