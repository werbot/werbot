package mongoconnector

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// refetchTo is a RefreshCredential that counts its calls and returns value.
func refetchTo(value string, calls *atomic.Int32) func(context.Context) (gateway.Secret, error) {
	return func(context.Context) (gateway.Secret, error) {
		calls.Add(1)
		return passwordSecret(value), nil
	}
}

// TestMongoRefetchOnAuthFailure: a password the database refuses (code 18)
// is read again once; a new value logs in on a new connection, the same
// value or a failed reread ends the session with HostUnreachable, without a
// second login. The fake always runs; the stand (WERBOT_TEST_MONGO) too
// when it is set.
func TestMongoRefetchOnAuthFailure(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		db := startDB(t, mongotest.Options{})
		refetchCases(t, configOf(t, db), marker, db.Conns)
	})
	t.Run("stand", func(t *testing.T) {
		refetchCases(t, standConfig(t), standPassword, nil)
	})
}

// refetchCases runs the cases against the database of cfg whose app user
// has password pass; conns counts its connections (nil: not countable).
func refetchCases(t *testing.T, cfg *mongodbv1.Config, pass string, conns func() int) {
	connections := func(want int) {
		if conns != nil {
			assert.Equal(t, want, conns())
		}
	}
	old := passwordSecret("old-" + pass)
	gwFor := func(refresh func(context.Context) (gateway.Secret, error)) *gw {
		return listenGW(t, gwOpts{config: cfg, secret: &old, hooks: gateway.SessionHooks{RefreshCredential: refresh}})
	}

	var calls atomic.Int32
	g := gwFor(refetchTo(pass, &calls))
	nc := g.conn(t)
	okReply(t, run(t, nc, 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}}))
	_ = nc.Close()
	require.NoError(t, g.serveErr(t), "the refetched password logs in")
	assert.Equal(t, int32(1), calls.Load())
	connections(2)

	for name, refresh := range map[string]func(context.Context) (gateway.Secret, error){
		"same value": refetchTo(string(old.Value), &calls),
		"reread failed": func(context.Context) (gateway.Secret, error) {
			calls.Add(1)
			return gateway.Secret{}, errors.New("credential store unavailable")
		},
	} {
		calls.Store(0)
		before := 0
		if conns != nil {
			before = conns()
		}
		err := gwFor(refresh).failed(t)
		require.ErrorIs(t, err, gateway.ErrTargetAuth, name)
		require.ErrorContains(t, err, "mongodb: connection failed: authentication failed", name)
		assert.NotContains(t, err.Error(), string(old.Value), name)
		assert.Equal(t, int32(1), calls.Load(), name)
		connections(before + 1)
	}
}

// TestDBConnectorsMapTargetAuth (mongodb): only AuthenticationFailed (18)
// on the login is the target's auth refusal; another command error, a
// network error or a good password is not.
func TestDBConnectorsMapTargetAuth(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	cfg := configOf(t, db)
	dial := func(pass string) error {
		up, err := dialUpstream(t.Context(), tcpDial, cfg, "app", passwordSecret(pass))
		if up != nil {
			up.close()
		}
		return err
	}
	require.NoError(t, dial(marker), "the right password")
	require.ErrorIs(t, dial("wrong"), gateway.ErrTargetAuth, "code 18")

	assert.NotErrorIs(t, authErr(&commandError{code: 13, msg: "not authorized"}), gateway.ErrTargetAuth, "another command error")
	refused := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	_, err := dialUpstream(t.Context(), refused, cfg, "app", passwordSecret(marker))
	require.Error(t, err)
	assert.NotErrorIs(t, err, gateway.ErrTargetAuth, "a network error")
}
