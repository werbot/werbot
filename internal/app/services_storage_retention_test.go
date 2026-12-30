package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestRecordingsLockedAndDeletedInTheirStore: with the stores of a server, a
// module locks each recording of A where it lies: one that v1.2.0 began, a
// sealed one in the bucket of the installation and one in the own bucket. The
// retention deletes none that is locked. With another own bucket set, those of
// the installation go and the one in the first bucket stays, and the other
// bucket gets no request for it; with the first one back it goes too. B, which
// records to the same bucket, keeps everything.
func TestRecordingsLockedAndDeletedInTheirStore(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	signer, err := session.LoadSigner(t.Context(), pool, box)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	install, first, second := fakes3.New(t), fakes3.New(t), fakes3.New(t)
	front, frontOfSecond := httptest.NewTLSServer(first.Config.Handler), httptest.NewTLSServer(second.Config.Handler)
	t.Cleanup(front.Close)
	t.Cleanup(frontOfSecond.Close)
	s3, err := recstore.NewS3(t.Context(), config.RecordingsS3{Endpoint: install.URL, Bucket: fakes3.Bucket, Region: "us-east-1", AccessKey: "k", SecretKey: "s"}, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	stores := orglife.NewStores(keys, s3, "s3", front.Client(), func(context.Context, uuid.UUID) error { return nil })
	storage, rec := orglife.NewStorage(pool, stores), session.NewRecordings(pool, stores, keys, signer, nil, nil)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	set := func(f dbtest.Fixture, url string) {
		t.Helper()
		_, err := storage.Set(principal.With(t.Context(), f.Principal(f.OwnerID)),
			orglife.StorageSettings{Endpoint: url, Bucket: fakes3.Bucket, Prefix: "werbot/", AccessKey: "AK"}, "secret")
		require.NoError(t, err)
	}
	record := func(f dbtest.Fixture, plain bool) *movedRecording {
		t.Helper()
		m := &movedRecording{f: f, sid: f.StartSession(t, pool, f.MemberID), rec: rec, last: hashchain.Genesis()}
		if plain { // as v1.2.0 began it
			exec("INSERT INTO recording (session_id, org_id, store) VALUES ($1, $2, 's3')", m.sid, f.OrgID)
		}
		require.NoError(t, m.chunk(t))
		require.NoError(t, m.finish(t))
		exec("UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", m.sid)
		exec("UPDATE recording SET verified_at = now() - interval '2 days' WHERE session_id = $1", m.sid) // its age counts from the later of the two
		return m
	}
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	legacy, sealed := record(a, true), record(a, false)
	set(a, front.URL)
	set(b, front.URL)
	own, inB := record(a, false), record(b, false)
	lies := func(m *movedRecording, f *fakes3.Server, prefix string) int {
		return f.Count(prefix + m.f.OrgID.String() + "/" + m.sid.String() + "/")
	}
	where := func() [4]int {
		return [4]int{lies(legacy, install, ""), lies(sealed, install, "orgs/"), lies(own, first, "werbot/"), lies(inB, first, "werbot/")}
	}
	retain := func() int {
		t.Helper()
		n, err := session.ApplyRecordingRetention(t.Context(), pool, stores, keys, nil, nil, time.Now(), nil)
		if err != nil {
			require.ErrorContains(t, err, "AccessDenied", "of the locked ones in the bucket of the installation")
		}
		return n
	}
	hold := func(on bool) {
		t.Helper()
		store, ctx := rec.ModuleStore(), tenancy.WithOrg(t.Context(), a.OrgID)
		found, err := store.Find(ctx, a.OrgID, recordings.Filter{UserIDs: []uuid.UUID{a.MemberID}})
		require.NoError(t, err)
		require.Len(t, found, 3)
		for _, r := range found {
			for _, o := range r.Objects {
				require.NoError(t, store.LegalHold(ctx, o, on), o.Key)
			}
		}
	}
	require.Equal(t, [4]int{2, 2, 2, 2}, where(), "a chunk and a manifest each")
	exec("UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", a.OrgID)

	hold(true)
	assert.Zero(t, retain())
	assert.Equal(t, [4]int{2, 2, 2, 2}, where())
	hold(false)

	set(a, frontOfSecond.URL)
	requests := len(second.Lines())
	assert.Equal(t, 2, retain())
	assert.Equal(t, [4]int{0, 0, 2, 2}, where())
	assert.Len(t, second.Lines(), requests, "no request for a recording of another bucket")
	assert.Zero(t, retain())

	set(a, front.URL)
	assert.True(t, own.verified(t), "nothing of it was touched")
	assert.Equal(t, 1, retain())
	assert.Equal(t, [4]int{0, 0, 0, 2}, where())
	assert.True(t, inB.verified(t))
}
