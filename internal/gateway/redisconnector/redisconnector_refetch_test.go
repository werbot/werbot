package redisconnector

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// refetchTo is a RefreshCredential that counts its calls and returns value.
func refetchTo(value string, calls *atomic.Int32) func(context.Context) (gateway.Secret, error) {
	return func(context.Context) (gateway.Secret, error) {
		calls.Add(1)
		return gateway.Secret{Kind: "password", Value: []byte(value)}, nil
	}
}

// auths is the number of AUTH commands the fake got.
func (f *fakeDB) auths() (n int) {
	for _, c := range f.commands() {
		if strings.EqualFold(c.args[0], "AUTH") {
			n++
		}
	}
	return n
}

// TestRedisRefetchOnAuthFailure: a password the database refuses is read
// again once; a new value logs in on a new connection, the same value or a
// failed reread ends the session with the database's refusal, without a
// second login. The fake always runs; the stand (WERBOT_TEST_REDIS) too
// when it is set.
func TestRedisRefetchOnAuthFailure(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		f := startFake(t)
		refetchCases(t, f.addr, appPass, f.auths)
	})
	t.Run("stand", func(t *testing.T) {
		refetchCases(t, standAddr(t, "WERBOT_TEST_REDIS"), standPassword, nil)
	})
}

// refetchCases runs the cases against the database at addr whose app user
// has password pass; auths counts its logins (nil: not countable).
func refetchCases(t *testing.T, addr, pass string, auths func() int) {
	logins := func(want int) {
		if auths != nil {
			assert.Equal(t, want, auths())
		}
	}
	old := "old-" + pass

	var calls atomic.Int32
	g := startGW(t, addr, gwOpts{secret: old, hooks: gateway.SessionHooks{RefreshCredential: refetchTo(pass, &calls)}})
	c := g.client(t)
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"), "the refetched password logs in")
	require.NoError(t, c.close(t, g))
	assert.Equal(t, int32(1), calls.Load())
	logins(2)

	for name, refresh := range map[string]func(context.Context) (gateway.Secret, error){
		"same value": refetchTo(old, &calls),
		"reread failed": func(context.Context) (gateway.Secret, error) {
			calls.Add(1)
			return gateway.Secret{}, errors.New("credential store unavailable")
		},
	} {
		calls.Store(0)
		before := 0
		if auths != nil {
			before = auths()
		}
		g := startGW(t, addr, gwOpts{secret: old, hooks: gateway.SessionHooks{RefreshCredential: refresh}})
		c := g.client(t)
		require.Equal(t, "-ERR werbot: connection to cache failed\r\n", c.read(t), name)
		c.eof(t)
		err := g.ended(t)
		require.ErrorIs(t, err, gateway.ErrTargetAuth, name)
		assert.NotContains(t, err.Error(), old, name)
		assert.Equal(t, int32(1), calls.Load(), name)
		logins(before + 1)
	}
}

// TestDBConnectorsMapTargetAuth (redis): only AUTH refusing the password
// (-WRONGPASS, -ERR invalid password) is the target's auth refusal; another
// AUTH error, a network error or a good password is not.
func TestDBConnectorsMapTargetAuth(t *testing.T) {
	f := startFake(t)
	cfg, err := resourceConfig(gateway.Resource{Config: configOf(t, f.addr, nil)})
	require.NoError(t, err)
	authErr := func(e string) { f.mu.Lock(); f.authErr = e; f.mu.Unlock() }
	dial := func(pass string) error {
		db, err := dialDB(t.Context(), tcpDial, cfg, login{user: "app", secret: gateway.Secret{Kind: "password", Value: []byte(pass)}})
		if db != nil {
			db.close()
		}
		return err
	}

	require.NoError(t, dial(appPass), "the right password")
	require.ErrorIs(t, dial("wrong"), gateway.ErrTargetAuth, "-WRONGPASS")
	authErr("ERR invalid password")
	require.ErrorIs(t, dial("wrong"), gateway.ErrTargetAuth, "-ERR invalid password (Redis before 6)")
	authErr("ERR AUTH <password> called without any password configured for the default user.")
	err = dial("wrong")
	require.ErrorIs(t, err, errAuth)
	assert.NotErrorIs(t, err, gateway.ErrTargetAuth, "another AUTH error")
	authErr("")

	refused := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	_, err = dialDB(t.Context(), refused, cfg, login{user: "app", secret: gateway.Secret{Value: []byte(appPass)}})
	require.Error(t, err)
	assert.NotErrorIs(t, err, gateway.ErrTargetAuth, "a network error")
}
