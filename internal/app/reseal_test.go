package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestReadsAfterReseal: every new secret of an organization has its key
// (TestNewSecretsUseOrgKey below names the columns); every reader reads the
// same before, with the values of v1.2.0, and after the reseal, also on a
// server that starts then. B does not change until its own turn.
func TestReadsAfterReseal(t *testing.T) {
	a := newMCPStage(t)
	b := a
	b.f = dbtest.Seed(t, a.pool)
	d := a.stage4.d
	readA, readB := storeSecrets(t, a), storeSecrets(t, b)
	wantA, wantB := readA.read(t), readB.read(t)
	stored := map[uuid.UUID][]string{}
	for _, org := range []uuid.UUID{a.f.OrgID, b.f.OrgID} {
		stored[org] = plains(sealedValues(t, a.sys, d.Keys, org))
		asV12(t, a.sys, d.Keys, d.Box, org)
		require.Equal(t, []string{d.Box.KeyID()}, keyIDs(sealedValues(t, a.sys, d.Keys, org)))
	}
	require.Equal(t, wantA, readA.read(t), "values of v1.2.0")
	require.Equal(t, wantB, readB.read(t))
	valuesB := sealedValues(t, a.sys, d.Keys, b.f.OrgID)

	res, err := orglife.Reseal(t.Context(), a.pool, d.Keys, a.f.OrgID)
	require.NoError(t, err)
	assert.Empty(t, res.Unmoved)
	assert.Equal(t, valuesB, sealedValues(t, a.sys, d.Keys, b.f.OrgID), "B is untouched")
	assert.Equal(t, wantA, readA.read(t))
	assert.Equal(t, wantB, readB.read(t))
	_, err = orglife.Reseal(t.Context(), a.pool, d.Keys, b.f.OrgID)
	require.NoError(t, err)
	d.Keys.ForgetAll() // as a server that starts
	assert.Equal(t, wantA, readA.read(t))
	assert.Equal(t, wantB, readB.read(t))
	for org, want := range stored {
		vs := sealedValues(t, a.sys, d.Keys, org)
		assert.Equal(t, want, plains(vs))
		ids := keyIDs(vs)
		require.Len(t, ids, 1)
		assert.Regexp(t, "^org:", ids[0])
	}

	// the key that was next in the rotation signs once it is the current one
	owner := a.f.Principal(a.f.OwnerID)
	_, err = d.Identity.FinishRotation(principal.With(t.Context(), owner), owner, identity.CAPurposeUser, true)
	require.NoError(t, err)
	ca, err := readA["ca"]()
	require.NoError(t, err)
	assert.NotEqual(t, wantA["ca"], ca)
}

// TestNewSecretsUseOrgKey: whatever the services store for an organization is
// sealed with its key, in every sealed column the catalog names.
func TestNewSecretsUseOrgKey(t *testing.T) {
	a := newMCPStage(t)
	b := a
	b.f = dbtest.Seed(t, a.pool)
	storeSecrets(t, a)
	storeSecrets(t, b)
	var ids []string
	for _, org := range []uuid.UUID{a.f.OrgID, b.f.OrgID} {
		id := keyIDs(sealedValues(t, a.sys, a.stage4.d.Keys, org))
		require.Len(t, id, 1)
		require.Regexp(t, "^org:[0-9a-f]{8}$", id[0])
		ids = append(ids, id...)
	}
	assert.NotEqual(t, ids[0], ids[1])
}

// TestServeReseals: a server that starts on the data of v1.2.0 moves the
// secrets by itself, serves meanwhile and says when nothing is left; it ends
// in time also while a job runs.
func TestServeReseals(t *testing.T) {
	s := newMCPStage(t)
	read := storeSecrets(t, s)
	want := read.read(t)
	d := s.stage4.d
	asV12(t, s.sys, d.Keys, d.Box, s.f.OrgID)

	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true, SecretKey: slices.Repeat([]byte{1}, 32)}
	withTestDefaults(t, &cfg)
	start := func() (stop func()) {
		return startServe(t, cfg, s.pool, nil, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	stop := start()
	res, err := http.Get("http://" + cfg.HTTPAddr + "/healthz") //nolint:noctx // loopback test server
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
	moved := func() bool {
		for _, v := range sealedValues(t, s.sys, d.Keys, s.f.OrgID) {
			if v.key == d.Box.KeyID() {
				return false
			}
		}
		return true
	}
	require.Eventually(t, moved, 30*time.Second, 100*time.Millisecond)
	stop()
	assert.Equal(t, want, read.read(t))

	stop = start() // nothing is left: the state says so
	require.Eventually(t, func() bool {
		var id string
		require.NoError(t, s.sys.QueryRow(context.WithoutCancel(t.Context()), "SELECT coalesce(resealed_key_id, '') FROM installation").Scan(&id))
		return id == d.Box.KeyID()
	}, 30*time.Second, 100*time.Millisecond)
	stop()
}
