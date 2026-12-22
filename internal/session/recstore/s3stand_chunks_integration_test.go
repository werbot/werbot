package recstore_test

import (
	"crypto/rand"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// distant sends each request after wait: a storage on loopback answers at once, a
// real one does not.
type distant struct {
	http.RoundTripper
	wait time.Duration
}

func (d *distant) RoundTrip(r *http.Request) (*http.Response, error) {
	time.Sleep(d.wait)
	return d.RoundTripper.RoundTrip(r)
}

// TestS3StandChunksReadAhead measures on the stand of make test-s3lock how long
// the chunks of an encrypted recording take when they are read one after another,
// as Verify does, and with Chunks, as an export does. It also needs the test
// database, so make test-s3lock does not run it.
func TestS3StandChunksReadAhead(t *testing.T) {
	ep := s3LockStand(t)
	_, _, bucket := s3LockBucket(t, ep)
	away := &distant{RoundTripper: &http.Transport{MaxIdleConnsPerHost: 10}}
	store, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: ep, Bucket: bucket, Region: "us-east-1", AccessKey: s3LockAccessKey, SecretKey: s3LockSecretKey,
	}, &http.Client{Transport: away}, nil)
	require.NoError(t, err)

	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	box, err := secretbox.New(secret, nil)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	signer, err := session.LoadSigner(t.Context(), pool, box)
	require.NoError(t, err)
	rec := session.NewRecordings(pool, session.StaticStores(store, "s3"), keys, signer, nil, nil)

	const chunks, size = 400, 32 << 10
	sid, last := f.StartSession(t, pool, f.MemberID), hashchain.Genesis()
	for seq := range chunks {
		gz := make([]byte, size)
		_, _ = rand.Read(gz)
		last = hashchain.Next(last, gz)
		require.NoError(t, rec.IngestChunk(t.Context(), f.OrgID, f.InstanceID, sid, seq, last, gz))
	}
	require.NoError(t, rec.FinishRecording(t.Context(), f.OrgID, f.InstanceID, sid, chunks, chunks*size, last))

	for _, away.wait = range []time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond} {
		began := time.Now()
		v, err := rec.Verify(t.Context(), f.Principal(f.OwnerID), sid)
		oneByOne := time.Since(began)
		require.NoError(t, err)
		require.True(t, v.Verified)
		began, got := time.Now(), 0
		require.NoError(t, rec.Chunks(t.Context(), f.OrgID, sid, func(seq int, _ []byte) error {
			assert.Equal(t, got, seq)
			got++
			return nil
		}))
		ahead := time.Since(began)
		assert.Equal(t, chunks, got)
		in6h := func(d time.Duration) int { return int(6 * time.Hour / (d / chunks)) }
		t.Logf("%d chunks of %d KiB, %s away: one by one %s (%d in 6 h), Chunks %s (%d in 6 h)",
			chunks, size>>10, away.wait, oneByOne, in6h(oneByOne), ahead, in6h(ahead))
		if away.wait > 0 {
			assert.Less(t, ahead, oneByOne/2)
		}
	}
}
