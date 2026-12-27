package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// files are the files below dir.
func files(t *testing.T, dir string) (names []string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, path)
		}
		return err
	}))
	return names
}

// TestRecordingOfGoneGateway: the recording that a gateway never finished goes by the end
// of its session, once nobody can run that session any more: the instance of a gateway
// that never comes back is deleted 24 hours after its certificate expired, an admin
// deletes it, or a gateway whose version is refused says that it does not run it.
func TestRecordingOfGoneGateway(t *testing.T) {
	const day = 24 * time.Hour
	for name, over := range map[string]func(t *testing.T, s agentStage, sid uuid.UUID, retain func(after time.Duration) int){
		"never back": func(t *testing.T, s agentStage, _ uuid.UUID, retain func(time.Duration) int) {
			s.lostGateway(t)
			for _, left := range []string{"1 day", "-23 hours"} {
				s.exec(t, "UPDATE gateway_instance SET cert_expires_at = now() + $2::interval WHERE id = $1", s.f.InstanceID, left)
				_, _, err := s.stage4.d.Gateways.GC(t.Context())
				require.NoError(t, err)
				require.Zero(t, retain(31*day), "the instance can come back")
			}
			s.exec(t, "UPDATE gateway_instance SET cert_expires_at = now() - interval '25 hours' WHERE id = $1", s.f.InstanceID)
			n, _, err := s.stage4.d.Gateways.GC(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
		},
		"deleted": func(t *testing.T, s agentStage, _ uuid.UUID, _ func(time.Duration) int) {
			require.NoError(t, s.stage4.d.Gateways.DeleteInstance(principal.With(t.Context(), s.f.Principal(s.f.OwnerID)), s.f.InstanceID))
			_, err := s.stage4.d.Sessions.EndLost(t.Context(), session.EndLostAfter)
			require.NoError(t, err)
		},
		"refused": func(t *testing.T, s agentStage, sid uuid.UUID, retain func(time.Duration) int) {
			s.lostGateway(t)
			s.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' WHERE id = $1", sid)
			require.NoError(t, s.d.Sessions.ForgetLost(t.Context(), s.f.OrgID, s.f.InstanceID, []uuid.UUID{sid}))
			require.Zero(t, retain(31*day), "it runs it")
			require.NoError(t, s.d.Sessions.ForgetLost(t.Context(), s.f.OrgID, s.f.InstanceID, nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAgentStage(t)
			dir := t.TempDir()
			stores := session.StaticStores(recstore.NewFS(dir), "fs")
			rec := session.NewRecordings(s.pool, stores, s.stage4.d.Keys, nil, nil, nil)
			m := &movedRecording{f: s.f, sid: s.f.StartSession(t, s.pool, s.f.MemberID), rec: rec, last: hashchain.Genesis()}
			require.NoError(t, m.chunk(t))
			s.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = $1", s.f.OrgID)
			retain := func(after time.Duration) int {
				t.Helper()
				n, err := session.ApplyRecordingRetention(t.Context(), s.pool, stores, s.stage4.d.Keys, nil, nil, time.Now().Add(after), nil)
				require.NoError(t, err)
				return n
			}
			require.Zero(t, retain(31*day), "the session goes on")
			require.NotEmpty(t, files(t, dir))
			over(t, s, m.sid, retain)
			assert.Zero(t, retain(29*day), "its age counts from the end of the session")
			assert.Equal(t, 1, retain(31*day))
			assert.Empty(t, files(t, dir))
		})
	}
}
