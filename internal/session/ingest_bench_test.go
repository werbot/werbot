package session_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/session"
)

// nullStore takes every chunk and keeps none.
type nullStore struct{ session.RecordingStore }

func (nullStore) Put(context.Context, uuid.UUID, uuid.UUID, int, []byte) (string, error) {
	return "", nil
}

// BenchmarkIngestChunk stores chunks of 64 KiB of output, about 37 KiB
// compressed, in one recording, whose key is cached: on the file system and
// without a store.
func BenchmarkIngestChunk(b *testing.B) {
	raw := make([]byte, 32<<10)
	_, _ = rand.Read(raw)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err := io.WriteString(zw, hex.EncodeToString(raw))
	require.NoError(b, err)
	require.NoError(b, zw.Close())
	for _, name := range []string{"fs", "null"} {
		b.Run(name, func(b *testing.B) {
			e := newRecEnv(b)
			if name == "null" {
				e.store.RecordingStore = nullStore{}
			}
			last, seq := hashchain.Genesis(), 0
			b.SetBytes(int64(gz.Len()))
			b.ReportAllocs()
			for b.Loop() {
				last = hashchain.Next(last, gz.Bytes())
				if err := e.rec.IngestChunk(b.Context(), e.f.OrgID, e.f.InstanceID, e.sid, seq, last, gz.Bytes()); err != nil {
					b.Fatal(err)
				}
				seq++
			}
		})
	}
}
