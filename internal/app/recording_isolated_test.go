package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

const ownBucketKind = "org:0123456789abcdef0123456789abcdef"

// removableBucket is Stores of an organization with a bucket of its own until
// removed is set; then new recordings go to the storage of the installation.
type removableBucket struct {
	session.Stores
	own     session.RecordingStore
	removed atomic.Bool
}

func (s *removableBucket) Current(ctx context.Context, orgID uuid.UUID) (string, error) {
	if s.removed.Load() {
		return s.Stores.Current(ctx, orgID)
	}
	return ownBucketKind, nil
}

func (s *removableBucket) For(ctx context.Context, orgID uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	switch {
	case kind != ownBucketKind:
		return s.Stores.For(ctx, orgID, kind, enc)
	case s.removed.Load():
		return nil, fmt.Errorf("no own bucket: %w", apperr.ErrUnavailable)
	}
	return s.own, nil
}

// TestSpoolGoesOnPastOneOrganizationsFailure: a recording that fails for its own
// bucket or for its lost key does not stop the gateway: it stays in the spool,
// at a chunk or at its end, and a later recording is sent, finished and verified
// meanwhile. When the bucket or the key returns, the first one is sent too.
func TestSpoolGoesOnPastOneOrganizationsFailure(t *testing.T) {
	for _, failing := range []string{"own bucket", "own bucket at the end", "key"} {
		t.Run(failing, func(t *testing.T) {
			g := newOutageRig(t)
			box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
			require.NoError(t, err)
			keys, err := orgkey.New(t.Context(), g.pool, box)
			require.NoError(t, err)
			t.Cleanup(keys.Close)
			signer, err := session.LoadSigner(t.Context(), g.pool, box)
			require.NoError(t, err)
			stores := &removableBucket{Stores: session.StaticStores(g.store, "fs"), own: recstore.NewFS(t.TempDir())}
			stores.removed.Store(failing == "key")
			g.rec = session.NewRecordings(g.pool, stores, keys, signer, nil, nil)
			g.up.rec = g.rec

			// the spool sends the sessions in the order of their ids
			first, second := *g, *g
			ids := []uuid.UUID{g.sid, g.f.StartSession(t, g.pool, g.f.MemberID)}
			slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
			first.sid, second.sid = ids[0], ids[1]

			chunk := func(seq int, prev []byte) (hash []byte) {
				var gz bytes.Buffer
				zw := gzip.NewWriter(&gz)
				_, err := zw.Write([]byte(recordedLine))
				require.NoError(t, err)
				require.NoError(t, zw.Close())
				hash = hashchain.Next(prev, gz.Bytes())
				require.NoError(t, first.sink.Append(first.sid, seq, hash, gz.Bytes()))
				return hash
			}
			hash := chunk(0, hashchain.Genesis())
			require.Eventually(t, func() bool { return first.sink.Pending(first.sid) == 0 }, 5*time.Second, 5*time.Millisecond)
			restore := func() { stores.removed.Store(false) }
			if failing == "key" {
				restore = g.replaceKey(t, keys)
			} else {
				stores.removed.Store(true)
			}
			if failing != "own bucket at the end" {
				chunk(1, hash)
			}
			require.NoError(t, first.sink.End(first.sid, "closed", nil, nil))
			require.NoError(t, first.sink.Close(first.sid))
			second.record(t)
			require.Eventually(t, func() bool { return second.verified(t) }, 10*time.Second, 20*time.Millisecond, "the second recording is sent")
			assert.False(t, first.verified(t))
			assert.Equal(t, "closed", first.endReason(t))

			restore()
			require.Eventually(t, func() bool { return first.verified(t) }, 10*time.Second, 20*time.Millisecond, "the first one is sent when it can be")
		})
	}
}

// replaceKey loses the data key of the organization and makes another one, and
// keys forgets the lost one. restore puts it back.
func (g *outageRig) replaceKey(t *testing.T, keys *orgkey.Keys) (restore func()) {
	t.Helper()
	var wrapped []byte
	var wrapKeyID string
	require.NoError(t, g.sys.QueryRow(t.Context(), "DELETE FROM org_key WHERE org_id = $1 RETURNING wrapped, wrap_key_id", g.f.OrgID).Scan(&wrapped, &wrapKeyID))
	keys.ForgetAll()
	_, _, err := keys.Seal(t.Context(), g.f.OrgID, []byte("a secret entered again"))
	require.NoError(t, err)
	return func() {
		_, err := g.sys.Exec(t.Context(), "UPDATE org_key SET wrapped = $2, wrap_key_id = $3 WHERE org_id = $1", g.f.OrgID, wrapped, wrapKeyID)
		require.NoError(t, err)
		keys.ForgetAll()
	}
}
