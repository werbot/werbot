package session_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

func init() {
	// a type that records its execs but has no sftp action
	connector.Register(connector.Type{Name: "execrec", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"execrec.connect", "execrec.exec"},
		Kinds: []connector.Kind{connector.KindExec}, Recorded: []connector.Kind{connector.KindExec}})
}

// asExec turns the session of e into an exec of command on a resource of type typ.
func (e recEnv) asExec(t *testing.T, typ, command string) {
	t.Helper()
	_, err := e.pool.Exec(t.Context(), "UPDATE resource SET type = $2 WHERE id = $1", e.f.ResourceID, typ)
	require.NoError(t, err)
	_, err = e.pool.Exec(t.Context(), "UPDATE session SET kind = 'exec', command = $2 WHERE id = $1", e.sid, command)
	require.NoError(t, err)
}

// Ruling G16: an SFTP session (an exec of internal:sftp on a type with an sftp
// action) is recorded as querylog; any other exec, or internal:sftp on a type
// without SFTP, stays lazy asciicast.
func TestRecordingsBeginSFTP(t *testing.T) {
	sftp := newRecEnv(t)
	sftp.asExec(t, "ssh", connector.SFTPCommand)
	require.NoError(t, sftp.begin(t))
	format, store, chunks, ok := sftp.recording(t)
	require.True(t, ok)
	assert.Equal(t, [3]any{"querylog", "fs", 0}, [3]any{format, store, chunks})
	assert.ErrorIs(t, sftp.rec.Begin(t.Context(), uuid.New(), sftp.sid), apperr.ErrNotFound, "a session of another organization")

	for name, c := range map[string]struct{ typ, command string }{
		"an exec":             {"ssh", "ls"},
		"a type without sftp": {"execrec", connector.SFTPCommand},
		"an unrecorded kind":  {"postgres", connector.SFTPCommand},
	} {
		e := newRecEnv(t)
		e.asExec(t, c.typ, c.command)
		require.NoError(t, e.begin(t), name)
		_, _, _, ok := e.recording(t)
		assert.False(t, ok, name)
	}

	terminal := newRecEnv(t) // a terminal running internal:sftp is no SFTP session
	_, err := terminal.pool.Exec(t.Context(), "UPDATE session SET command = $2 WHERE id = $1", terminal.sid, connector.SFTPCommand)
	require.NoError(t, err)
	require.NoError(t, terminal.begin(t))
	_, _, _, ok = terminal.recording(t)
	assert.False(t, ok)
}
