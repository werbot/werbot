package session_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// TestR2Recording: a recording in R2 is read and verified though nothing there
// keeps the version of a chunk, and an exchanged chunk is still found: by the hash
// chain of a plain recording, by the seal of a sealed one.
func TestR2Recording(t *testing.T) {
	for name, sealed := range map[string]bool{"plain": false, "sealed": true} {
		t.Run(name, func(t *testing.T) {
			e := newRecEnv(t)
			store, err := recstore.NewS3(t.Context(), config.RecordingsS3{
				Endpoint: fakes3.R2Endpoint, Bucket: fakes3.Bucket, Region: "auto", AccessKey: "k", SecretKey: "s",
			}, fakes3.New(t).R2Client(), nil)
			require.NoError(t, err)
			e.store.RecordingStore = store
			if !sealed {
				e.legacy(t, e.sid, e.f.OrgID)
			}
			gz, hashes := makeChunks(t, 3)
			e.ingestAll(t, gz, hashes)
			require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
			assert.Equal(t, session.Verification{Verified: true}, e.verify(t))
			got, err := e.chunks(t, e.f.OrgID)
			require.NoError(t, err)
			assert.Len(t, got, 3)

			first := e.body(t, store, 0)
			require.NotEmpty(t, first)
			_, err = store.Put(t.Context(), e.f.OrgID, e.sid, 1, []byte(first))
			require.NoError(t, err)
			assert.Equal(t, session.Verification{Reason: session.ReasonChainMismatch}, e.verify(t))
			_, err = e.chunks(t, e.f.OrgID)
			require.ErrorIs(t, err, map[bool]error{true: session.ErrChunkDamaged, false: session.ErrChain}[sealed])
		})
	}
}
