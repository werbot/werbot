package system_test

import (
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/system"
)

func TestLicensesLoadTampered(t *testing.T) {
	e := newLicEnv(t)
	ctx := context.Background()
	_, err := e.set(e.as(e.f.OwnerID), e.token(t, nil))
	require.NoError(t, err)
	require.NoError(t, e.lic.Load(ctx))
	require.Equal(t, license.StatusValid, e.lic.Current().Status, "control: the uploaded license loads")
	enforce, configure := e.lic.Grant("saml")
	require.True(t, enforce && configure)
	require.NotContains(t, e.logs.String(), "license invalid")

	_, err = e.pool.Exec(ctx, "UPDATE license SET payload = payload || '\\x20'::bytea")
	require.NoError(t, err)
	require.NoError(t, e.lic.Load(ctx))
	assert.Equal(t, license.StatusNone, e.lic.Current().Status, "a payload edited in the database")
	enforce, configure = e.lic.Grant("saml")
	assert.False(t, enforce || configure)
	assert.Contains(t, e.logs.String(), "license invalid")

	// A correctly signed license of another installation, written around the API.
	_, payload, sig, err := license.Parse(e.token(t, func(p *license.Payload) { p.Aud = uuid.NewString() }))
	require.NoError(t, err)
	_, err = e.pool.Exec(ctx, "UPDATE license SET payload = $1, signature = $2", payload, sig)
	require.NoError(t, err)
	require.NoError(t, e.lic.Load(ctx))
	assert.Equal(t, license.StatusNone, e.lic.Current().Status, "a license of another installation")

	get, err := e.lic.Get(ctx)
	require.NoError(t, err)
	assert.Equal(t, license.StatusNone, get.State.Status, "Get verifies the row too")
}

// fakeStore serves one license row and counts the reads.
type fakeStore struct {
	mu    sync.Mutex
	id    uuid.UUID
	row   *system.StoredLicense
	loads int
}

func (s *fakeStore) InstallationID(context.Context) (uuid.UUID, error) { return s.id, nil }

func (s *fakeStore) License(context.Context) (*system.StoredLicense, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loads++
	return s.row, nil
}

func (s *fakeStore) put(row *system.StoredLicense) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.row = row
}

func (s *fakeStore) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

func TestLicensesRunReload(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{id: uuid.New()}
		now := time.Now()
		stored := func(id string, features ...string) *system.StoredLicense {
			tok, err := license.Sign(license.Payload{V: 1, ID: id, KID: "test", Aud: store.id.String(),
				IssuedAt: now, ExpiresAt: now.AddDate(1, 0, 0), Features: append([]string{"saml"}, features...)}, priv)
			require.NoError(t, err)
			_, payload, sig, err := license.Parse(tok)
			require.NoError(t, err)
			return &system.StoredLicense{Payload: payload, Signature: sig, State: "valid"}
		}
		store.put(stored("lic-1"))
		lic := system.NewLicenses(system.LicenseConfig{Store: store, Keys: map[string]ed25519.PublicKey{"test": pub},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

		var mu sync.Mutex
		changes, reloads := 0, 0 // onReload calls with changed true, with changed false
		onReload := func(_ context.Context, changed bool) {
			mu.Lock()
			defer mu.Unlock()
			if changed {
				changes++
			} else {
				reloads++
			}
		}
		changed := func() int { mu.Lock(); defer mu.Unlock(); return changes }
		unchanged := func() int { mu.Lock(); defer mu.Unlock(); return reloads }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- lic.Run(ctx, lic.Current(), onReload) }()
		synctest.Wait()
		assert.Zero(t, store.reads())

		lic.Changed()
		synctest.Wait()
		assert.Equal(t, 1, store.reads(), "a signal reloads")
		assert.Equal(t, 1, changed())
		assert.Equal(t, "lic-1", lic.Current().Payload.ID)

		lic.Changed()
		synctest.Wait()
		assert.Equal(t, 2, store.reads(), "a signal reloads")
		assert.Equal(t, 1, changed(), "a signal without a change is no change")
		assert.Equal(t, 1, unchanged(), "a reload without a change is reported unchanged")

		store.put(stored("lic-1", "scim"))
		lic.Changed()
		synctest.Wait()
		assert.Equal(t, 2, changed(), "the same license id with other features")

		time.Sleep(system.ReloadEvery)
		synctest.Wait()
		assert.Equal(t, 4, store.reads(), "the hourly reload")
		assert.Equal(t, 2, changed(), "nothing changed")
		assert.Equal(t, 2, unchanged(), "the hourly reload is reported unchanged")

		store.put(stored("lic-2"))
		time.Sleep(system.ReloadEvery)
		synctest.Wait()
		assert.Equal(t, 5, store.reads())
		assert.Equal(t, 3, changed(), "another license id")

		store.put(nil)
		time.Sleep(system.ReloadEvery)
		synctest.Wait()
		assert.Equal(t, 4, changed(), "the license is gone")
		assert.Equal(t, license.StatusNone, lic.Current().Status)

		cancel()
		assert.NoError(t, <-done)
	})
}

// A license loaded after the caller took its baseline but before Run starts
// (a Set on this replica reloads synchronously) still reports changed.
func TestLicensesRunSetBeforeRun(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{id: uuid.New()}
		lic := system.NewLicenses(system.LicenseConfig{Store: store, Keys: map[string]ed25519.PublicKey{"test": pub},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		require.NoError(t, lic.Load(t.Context()))
		since := lic.Current() // what the caller acted on: none

		now := time.Now()
		tok, err := license.Sign(license.Payload{V: 1, ID: "lic-1", KID: "test", Aud: store.id.String(),
			IssuedAt: now, ExpiresAt: now.AddDate(1, 0, 0), Features: []string{"saml"}}, priv)
		require.NoError(t, err)
		_, payload, sig, err := license.Parse(tok)
		require.NoError(t, err)
		store.put(&system.StoredLicense{Payload: payload, Signature: sig, State: "valid"})
		require.NoError(t, lic.Load(t.Context())) // the Set's own reload
		require.Equal(t, license.StatusValid, lic.Current().Status)

		changes := 0
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- lic.Run(ctx, since, func(_ context.Context, changed bool) {
				if changed {
					changes++
				}
			})
		}()
		lic.Changed() // the Set's NOTIFY
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)
		assert.Equal(t, 1, changes, "the change from the baseline reports changed")
	})
}
