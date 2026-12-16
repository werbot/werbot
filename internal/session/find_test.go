package session_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// stored inserts a session of user on resource over [started, ended] with a
// recording of the chunk versions; signed marks it finished.
func (e recEnv) stored(t *testing.T, f dbtest.Fixture, user, resource uuid.UUID, started, ended time.Time, versions []string, manifest *string, signed bool) uuid.UUID {
	t.Helper()
	var sid uuid.UUID
	require.NoError(t, e.pool.QueryRow(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, client_ip, kind, started_at, ended_at, end_reason)
		VALUES ($1, $2, $3, $4, '10.0.0.1', 'terminal', $5, $6, 'closed') RETURNING id`, f.OrgID, user, resource, f.GatewayID, started, ended).Scan(&sid))
	var sig []byte
	if signed {
		sig = make([]byte, 64)
	}
	e.exec(t, `INSERT INTO recording (session_id, org_id, store, chunks, chunk_versions, manifest_version, manifest_signature)
		VALUES ($1, $2, 'fs', $3, $4, $5, $6)`, sid, f.OrgID, max(len(versions), 1), versions, manifest, sig)
	return sid
}

func TestFindRecordings(t *testing.T) {
	e := newRecEnv(t)
	f, b := e.f, dbtest.Seed(t, e.pool)
	other := dbtest.Resource(t, e.pool, f.OrgID, "db", nil)
	e.exec(t, "INSERT INTO resource_label (resource_id, org_id, key, value) VALUES ($1, $2, 'env', 'prod'), ($1, $2, 'team', 'core')", f.ResourceID, f.OrgID)
	t0 := time.Date(2030, 3, 1, 10, 0, 0, 0, time.UTC)
	mv := "3"
	s1 := e.stored(t, f, f.MemberID, f.ResourceID, t0, t0.Add(time.Hour), []string{"1", "2"}, &mv, true)
	s2 := e.stored(t, f, f.OtherMemberID, other, t0.Add(2*time.Hour), t0.Add(3*time.Hour), []string{}, nil, true) // before versions: no manifest object
	unfinished := e.stored(t, f, f.MemberID, f.ResourceID, t0, t0.Add(time.Hour), []string{"1"}, nil, false)
	foreign := e.stored(t, b, b.MemberID, b.ResourceID, t0, t0.Add(time.Hour), []string{"1"}, nil, true)

	r1 := recordings.Recording{OrgID: f.OrgID, SessionID: s1, UserID: &f.MemberID, ResourceID: &f.ResourceID,
		Labels: map[string]string{"env": "prod", "team": "core"}, StartedAt: t0, EndedAt: t0.Add(time.Hour),
		Objects: []recordings.Object{{Key: session.ChunkKey(f.OrgID, s1, 0), Version: "1"}, {Key: session.ChunkKey(f.OrgID, s1, 1), Version: "2"},
			{Key: session.ManifestKey(f.OrgID, s1), Version: "3"}}}
	r2 := recordings.Recording{OrgID: f.OrgID, SessionID: s2, UserID: &f.OtherMemberID, ResourceID: &other,
		Labels: map[string]string{}, StartedAt: t0.Add(2 * time.Hour), EndedAt: t0.Add(3 * time.Hour),
		Objects: []recordings.Object{{Key: session.ChunkKey(f.OrgID, s2, 0)}}}

	for name, tc := range map[string]struct {
		filter recordings.Filter
		want   []recordings.Recording
	}{
		"session":             {recordings.Filter{SessionIDs: []uuid.UUID{s1, unfinished, foreign}}, []recordings.Recording{r1}},
		"user, finished only": {recordings.Filter{UserIDs: []uuid.UUID{f.MemberID}}, []recordings.Recording{r1}},
		"resource":            {recordings.Filter{ResourceIDs: []uuid.UUID{other}}, []recordings.Recording{r2}},
		"lists are OR":        {recordings.Filter{SessionIDs: []uuid.UUID{s1}, UserIDs: []uuid.UUID{f.OtherMemberID}}, []recordings.Recording{r1, r2}},
		"from":                {recordings.Filter{UserIDs: []uuid.UUID{f.MemberID, f.OtherMemberID}, From: t0.Add(time.Hour)}, []recordings.Recording{r2}},
		"to":                  {recordings.Filter{UserIDs: []uuid.UUID{f.MemberID, f.OtherMemberID}, To: t0.Add(2 * time.Hour)}, []recordings.Recording{r1}},
		"window":              {recordings.Filter{ResourceIDs: []uuid.UUID{f.ResourceID, other}, From: t0.Add(30 * time.Minute), To: t0.Add(150 * time.Minute)}, []recordings.Recording{r1, r2}},
		"no match":            {recordings.Filter{UserIDs: []uuid.UUID{f.AdminID}}, []recordings.Recording{}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := e.rec.Find(t.Context(), f.OrgID, tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, utc(got))
		})
	}

	got, err := e.rec.Find(t.Context(), b.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{s1, s2}})
	require.NoError(t, err)
	assert.Empty(t, got, "another organization finds none of them")
	_, err = e.rec.Find(t.Context(), f.OrgID, recordings.Filter{From: t0})
	require.EqualError(t, err, "recordings: empty filter")
}

func utc(rs []recordings.Recording) []recordings.Recording {
	for i := range rs {
		rs[i].StartedAt, rs[i].EndedAt = rs[i].StartedAt.UTC(), rs[i].EndedAt.UTC()
	}
	return rs
}
