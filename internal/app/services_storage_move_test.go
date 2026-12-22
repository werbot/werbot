package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// movedRecording is a session of f whose recording the test sends as a gateway
// does; a refused chunk is sent again.
type movedRecording struct {
	f    dbtest.Fixture
	sid  uuid.UUID
	rec  *session.Recordings
	last []byte
	seq  int
	size int64
}

func (m *movedRecording) chunk(t *testing.T) error {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err := zw.Write([]byte("[0.1, \"o\", \"line\"]\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	hash := hashchain.Next(m.last, gz.Bytes())
	if err := m.rec.IngestChunk(t.Context(), m.f.OrgID, m.f.InstanceID, m.sid, m.seq, hash, gz.Bytes()); err != nil {
		return err
	}
	m.last, m.seq, m.size = hash, m.seq+1, m.size+int64(gz.Len())
	return nil
}

func (m *movedRecording) finish(t *testing.T) error {
	t.Helper()
	return m.rec.FinishRecording(t.Context(), m.f.OrgID, m.f.InstanceID, m.sid, m.seq, m.size, m.last)
}

func (m *movedRecording) verified(t *testing.T) bool {
	t.Helper()
	v, err := m.rec.Verify(t.Context(), m.f.Principal(m.f.OwnerID), m.sid)
	require.NoError(t, err)
	return v.Verified
}

// TestRecordingWaitsForItsBucket: the bucket of an organization changes while a
// session is recorded. Its later chunks and its manifest are refused and nothing
// of it reaches the other bucket; when the settings return it goes on, ends and
// verifies. Another organization records in the first bucket all the time.
func TestRecordingWaitsForItsBucket(t *testing.T) {
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	signer, err := session.LoadSigner(t.Context(), pool, box)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)

	first, second := fakes3.New(t), fakes3.New(t)
	front, frontOfSecond := httptest.NewTLSServer(first.Config.Handler), httptest.NewTLSServer(second.Config.Handler)
	t.Cleanup(front.Close)
	t.Cleanup(frontOfSecond.Close)
	stores := orglife.NewStores(keys, recstore.NewFS(t.TempDir()), "fs", front.Client(), func(context.Context, uuid.UUID) error { return nil })
	storage := orglife.NewStorage(pool, stores)
	rec := session.NewRecordings(pool, stores, keys, signer, nil, nil)
	set := func(f dbtest.Fixture, url string) {
		t.Helper()
		_, err := storage.Set(principal.With(t.Context(), f.Principal(f.OwnerID)),
			orglife.StorageSettings{Endpoint: url, Bucket: fakes3.Bucket, AccessKey: "AK"}, "secret")
		require.NoError(t, err)
	}
	begin := func() *movedRecording {
		t.Helper()
		f := dbtest.Seed(t, pool)
		set(f, front.URL)
		m := &movedRecording{f: f, sid: f.StartSession(t, pool, f.MemberID), rec: rec, last: hashchain.Genesis()}
		require.NoError(t, m.chunk(t))
		return m
	}
	a, b := begin(), begin()
	objects := func(f *fakes3.Server, m *movedRecording) int {
		return f.Count(m.f.OrgID.String() + "/" + m.sid.String() + "/")
	}

	set(a.f, frontOfSecond.URL)
	require.ErrorIs(t, a.chunk(t), apperr.ErrResourceExhausted)
	require.ErrorIs(t, a.finish(t), apperr.ErrResourceExhausted)
	_, err = rec.Verify(t.Context(), a.f.Principal(a.f.OwnerID), a.sid)
	require.Error(t, err, "nobody says that chunks are missing")
	assert.Equal(t, 1, objects(first, a))
	assert.Zero(t, objects(second, a))
	require.NoError(t, b.chunk(t))

	set(a.f, front.URL)
	for _, m := range []*movedRecording{a, b} {
		require.NoError(t, m.chunk(t))
		require.NoError(t, m.finish(t))
		assert.True(t, m.verified(t))
		assert.Equal(t, m.seq+1, objects(first, m), "the chunks and the manifest")
		assert.Zero(t, objects(second, m))
	}
}
