package session_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

func TestModuleStore(t *testing.T) {
	until := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

	e := newLockEnv(t)
	ctx := tenancy.WithOrg(t.Context(), e.f.OrgID)
	s3 := e.rec.ModuleStore()
	assert.Equal(t, "s3", s3.Kind())
	lc, err := s3.LockConfig(ctx)
	require.NoError(t, err)
	assert.True(t, lc.Enabled)
	e.finished(t)
	found, err := s3.Find(ctx, e.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{e.sid}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, e.sid, found[0].SessionID)
	o := found[0].Objects[0]
	require.NoError(t, s3.Retain(ctx, o, recordings.ModeCompliance, until))
	require.NoError(t, s3.LegalHold(ctx, o, true))
	held, err := s3.LegalHoldOf(ctx, o)
	require.NoError(t, err)
	assert.True(t, held)
	assert.Equal(t, []string{"retain " + o.Key + "@1 COMPLIANCE 2030-01-01T00:00:00Z", "hold " + o.Key + "@1 true"}, e.mem.locks)

	fs := session.NewRecordings(e.pool, session.StaticStores(recstore.NewFS(t.TempDir()), "fs"), e.keys, e.signer, nil, nil).ModuleStore()
	assert.Equal(t, "fs", fs.Kind())
	_, err = fs.LockConfig(ctx)
	require.ErrorIs(t, err, recordings.ErrLockUnsupported)
	require.ErrorIs(t, fs.Retain(ctx, o, recordings.ModeGovernance, until), recordings.ErrLockUnsupported)
	require.ErrorIs(t, fs.LegalHold(ctx, o, true), recordings.ErrLockUnsupported)
	_, err = fs.LegalHoldOf(ctx, o)
	require.ErrorIs(t, err, recordings.ErrLockUnsupported)
}
