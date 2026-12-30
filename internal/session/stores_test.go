package session_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

func TestStaticStores(t *testing.T) {
	one := newMemStore()
	stores := session.StaticStores(one, "s3")
	for _, org := range []uuid.UUID{uuid.New(), uuid.New()} {
		for _, encVersion := range []int16{0, 1} {
			s, err := stores.For(t.Context(), org, "org", encVersion)
			require.NoError(t, err)
			assert.Same(t, one, s)
		}
		kind, err := stores.Current(t.Context(), org)
		require.NoError(t, err)
		assert.Equal(t, "s3", kind)
		release, err := stores.Acquire(t.Context(), org)
		require.NoError(t, err)
		release()
	}
}
