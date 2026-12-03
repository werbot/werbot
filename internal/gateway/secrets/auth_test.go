package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

func TestHostAuthMaterial(t *testing.T) {
	store := func(method string) secrets.Store { return secrets.Store{ID: uuid.New(), AuthMethod: method} }

	t.Run("jwt", func(t *testing.T) {
		ctl := &fakeControl{jwt: "workload-jwt", exp: time.Now().Add(5 * time.Minute), secret: "wrong-material"}
		st := store("jwt")
		m, ttl, err := (&hostAuth{ctl: ctl}).Login(t.Context(), st)
		require.NoError(t, err)
		assert.Equal(t, "workload-jwt", m)
		assert.InDelta(t, 5*time.Minute, ttl, float64(5*time.Second))
		assert.Equal(t, []uuid.UUID{st.ID}, ctl.jwtCalls)
		assert.Empty(t, ctl.authCalls, "a jwt store never asks for a stored secret")
	})

	for _, method := range []string{"approle", "token"} {
		t.Run(method, func(t *testing.T) {
			ctl := &fakeControl{jwt: "wrong-material", secret: "stored-secret"}
			st := store(method)
			m, ttl, err := (&hostAuth{ctl: ctl}).Login(t.Context(), st)
			require.NoError(t, err)
			assert.Equal(t, "stored-secret", m)
			assert.Zero(t, ttl)
			assert.Equal(t, []uuid.UUID{st.ID}, ctl.authCalls)
			assert.Empty(t, ctl.jwtCalls)
		})
	}

	t.Run("kubernetes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		old := serviceAccountTokenPath
		serviceAccountTokenPath = path
		t.Cleanup(func() { serviceAccountTokenPath = old })
		ctl := &fakeControl{}
		a := &hostAuth{ctl: ctl, podToken: true}

		require.NoError(t, os.WriteFile(path, []byte("sa-token-1\n"), 0o600))
		m, ttl, err := a.Login(t.Context(), store("kubernetes"))
		require.NoError(t, err)
		assert.Equal(t, "sa-token-1", m)
		assert.Zero(t, ttl)

		// the projected token rotates: every login reads the file again
		require.NoError(t, os.WriteFile(path, []byte(" sa-token-2 \n"), 0o600))
		m, _, err = a.Login(t.Context(), store("kubernetes"))
		require.NoError(t, err)
		assert.Equal(t, "sa-token-2", m)
		assert.Empty(t, ctl.jwtCalls)
		assert.Empty(t, ctl.authCalls)

		require.NoError(t, os.Remove(path))
		_, _, err = a.Login(t.Context(), store("kubernetes"))
		require.ErrorIs(t, err, secrets.ErrUnavailable)
	})

	// A gateway that denies local targets (the embedded one) refuses the
	// method before it reads the token: a readable token file would log in.
	t.Run("kubernetes without pod token", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(path, []byte("sa-token-1\n"), 0o600))
		old := serviceAccountTokenPath
		serviceAccountTokenPath = path
		t.Cleanup(func() { serviceAccountTokenPath = old })
		m, _, err := (&hostAuth{ctl: &fakeControl{}}).Login(t.Context(), store("kubernetes"))
		require.ErrorIs(t, err, secrets.ErrUnavailable)
		assert.Empty(t, m, "the token file is never read")
	})

	t.Run("failures", func(t *testing.T) {
		ctl := &fakeControl{err: errControl}
		for _, method := range []string{"jwt", "approle", "token", "ldap", ""} {
			m, _, err := (&hostAuth{ctl: ctl}).Login(t.Context(), store(method))
			require.ErrorIs(t, err, secrets.ErrUnavailable, method)
			assert.Empty(t, m)
			if strings.Contains(err.Error(), errControl.Error()) {
				t.Fatal("the control error text is wrapped into the login error")
			}
		}
	})
}

var errControl = errors.New("control-detail-marker")
