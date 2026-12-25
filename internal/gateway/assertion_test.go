package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jwtExpiring is a token whose payload carries exp (the signature is never read).
func jwtExpiring(exp time.Time, nonce int) Secret {
	enc := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{"exp":%d,"jti":"%d"}`, exp.Unix(), nonce)
	return Secret{Kind: "jwt", Value: []byte(enc([]byte(`{"alg":"ES256"}`)) + "." + enc([]byte(payload)) + ".sig")}
}

func TestNewAssertion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, fail := 0, false
		fetch := func(context.Context) (Secret, error) {
			calls++
			if fail {
				return Secret{}, errors.New("server down")
			}
			return jwtExpiring(time.Now().Add(5*time.Minute), calls), nil
		}
		a := NewAssertion(fetch)

		first, err := a()
		require.NoError(t, err)
		assert.Equal(t, 1, calls, "the first call fetches")

		time.Sleep(3 * time.Minute)
		again, err := a()
		require.NoError(t, err)
		assert.Equal(t, first, again)
		assert.Equal(t, 1, calls, "after 3 minutes the cached one is used")

		time.Sleep(time.Minute + time.Second) // 59 s before exp
		fresh, err := a()
		require.NoError(t, err)
		assert.Equal(t, 2, calls, "refreshed 1 minute before exp")
		assert.NotEqual(t, first, fresh)

		fail = true
		time.Sleep(4 * time.Minute) // within the last minute of fresh
		kept, err := a()
		require.NoError(t, err, "a failed refresh keeps the old value until exp")
		assert.Equal(t, fresh, kept)
		time.Sleep(2 * time.Minute) // past exp
		_, err = a()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "ES256", "the error carries no token")
	})
}

// A value that is no JWT with an exp is refused, never used or logged.
func TestNewAssertionRejectsMalformed(t *testing.T) {
	a := NewAssertion(func(context.Context) (Secret, error) {
		return Secret{Kind: "jwt", Value: []byte("not-a-jwt-secret")}, nil
	})
	_, err := a()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not-a-jwt-secret")
}
