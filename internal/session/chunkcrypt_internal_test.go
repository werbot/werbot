package session

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChunkCrypt: a sealed chunk is 28 bytes longer, never the same twice, holds
// no plain text and opens only at its own place, also with the same key. The
// associated data is part of the stored format.
func TestChunkCrypt(t *testing.T) {
	block, err := aes.NewCipher(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	a, err := cipher.NewGCMWithRandomNonce(block)
	require.NoError(t, err)
	org, sid := uuid.MustParse("11111111-1111-4111-8111-111111111111"), uuid.MustParse("22222222-2222-4222-8222-222222222222")
	assert.Equal(t, "11111111-1111-4111-8111-111111111111|22222222-2222-4222-8222-222222222222|12", string(chunkAAD(org, sid, 12)))

	gz := []byte("a chunk of the recording")
	obj := sealChunk(a, org, sid, 12, gz)
	assert.Len(t, obj, len(gz)+chunkOverhead)
	assert.NotContains(t, string(obj), "chunk")
	assert.NotEqual(t, obj, sealChunk(a, org, sid, 12, gz))
	got, err := openChunk(a, org, sid, 12, obj)
	require.NoError(t, err)
	assert.Equal(t, gz, got)

	changed := bytes.Clone(obj)
	changed[len(changed)-1] ^= 1
	for name, open := range map[string]func() ([]byte, error){
		"organization": func() ([]byte, error) { return openChunk(a, uuid.New(), sid, 12, obj) },
		"session":      func() ([]byte, error) { return openChunk(a, org, uuid.New(), 12, obj) },
		"number":       func() ([]byte, error) { return openChunk(a, org, sid, 1, obj) },
		"changed":      func() ([]byte, error) { return openChunk(a, org, sid, 12, changed) },
		"cut":          func() ([]byte, error) { return openChunk(a, org, sid, 12, obj[:len(obj)-1]) },
		"plain":        func() ([]byte, error) { return openChunk(a, org, sid, 12, gz) },
		"empty":        func() ([]byte, error) { return openChunk(a, org, sid, 12, nil) },
	} {
		got, err := open()
		require.ErrorIs(t, err, errChunkDamaged, name)
		assert.Empty(t, got, name)
	}
}
