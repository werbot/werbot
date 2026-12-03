package redisconnector

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
)

// The databases stand (deploy/e2e/databases.yaml): the password of the
// app and agent users and the stand's CA (gencerts.sh).
const (
	standPassword = "werbot-stand-pw" //nolint:gosec // the stand's test accounts, not a credential
	standCA       = "../../../deploy/e2e/databases/tls/ca.pem"
)

// standAddr is the stand's Redis named by env (make e2e-databases sets
// WERBOT_TEST_REDIS and WERBOT_TEST_REDIS_TLS); without it the test skips.
func standAddr(t *testing.T, env string) string {
	t.Helper()
	addr := os.Getenv(env)
	if addr == "" {
		t.Skip(env + " is not set (make e2e-databases)")
	}
	return addr
}

// goRedis is a go-redis client of protocol proto through the gateway at addr.
func goRedis(t *testing.T, addr string, proto int) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: addr, Protocol: proto, MaxRetries: -1})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestRedisClientsIntegration runs go-redis over RESP2 and RESP3 through
// the gateway against Redis 8 (Ruling TS): commands, a pipeline, pub/sub,
// a transaction whose destructive command the gateway refuses, the
// session's database user, and an agent whose writes the database refuses.
func TestRedisClientsIntegration(t *testing.T) {
	addr := standAddr(t, "WERBOT_TEST_REDIS")
	for _, proto := range []int{2, 3} {
		t.Run("resp"+strconv.Itoa(proto), func(t *testing.T) {
			ctx := t.Context()
			g := startGW(t, addr, gwOpts{secret: standPassword, hooks: denyDestructive("no flush")})
			c := goRedis(t, g.addr, proto)
			key := "werbot:it:" + strconv.Itoa(proto)
			require.NoError(t, c.Set(ctx, key, "v", time.Minute).Err())
			require.Equal(t, "v", c.Get(ctx, key).Val())

			pipe := c.Pipeline()
			for range 100 {
				pipe.Incr(ctx, key+":n")
			}
			_, err := pipe.Exec(ctx)
			require.NoError(t, err)
			require.Equal(t, "100", c.Get(ctx, key+":n").Val())
			require.NoError(t, c.Del(ctx, key+":n").Err())

			pubsub(t, c, key)

			_, err = c.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Set(ctx, key, "w", time.Minute)
				p.FlushAll(ctx)
				return nil
			})
			require.ErrorContains(t, err, "EXECABORT")
			require.Equal(t, "v", c.Get(ctx, key).Val(), "the aborted transaction changed nothing")

			info, err := c.ClientInfo(ctx).Result()
			require.NoError(t, err)
			assert.Equal(t, "app", info.User)

			agent := startGW(t, addr, gwOpts{secret: standPassword, hooks: agentHooks(nil)})
			ac := goRedis(t, agent.addr, proto)
			require.Equal(t, "v", ac.Get(ctx, key).Val())
			require.ErrorContains(t, ac.Set(ctx, key, "x", 0).Err(), "NOPERM", "the agent's read-only user is the database's to enforce")
		})
	}
}

// pubsub subscribes through c and receives a message published through c.
func pubsub(t *testing.T, c *redis.Client, key string) {
	t.Helper()
	ctx := t.Context()
	sub := c.Subscribe(ctx, key+":ch")
	defer sub.Close() //nolint:errcheck // test client
	_, err := sub.Receive(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Publish(ctx, key+":ch", "hello").Err())
	select {
	case m := <-sub.Channel():
		require.Equal(t, "hello", m.Payload)
	case <-time.After(5 * time.Second):
		t.Fatal("the published message did not arrive")
	}
}

// TestRedisTLSIntegration logs in to the stand's TLS port with tls_mode
// verify-full and the stand's CA (Ruling C3).
func TestRedisTLSIntegration(t *testing.T) {
	addr := standAddr(t, "WERBOT_TEST_REDIS_TLS")
	ca, err := os.ReadFile(standCA)
	require.NoError(t, err)
	g := startGW(t, addr, gwOpts{secret: standPassword, cfg: func(c *redisv1.Config) {
		c.TlsMode, c.CaPem = "verify-full", string(ca)
	}})
	c := goRedis(t, g.addr, 3)
	require.Equal(t, "PONG", c.Ping(t.Context()).Val())

	bad := startGW(t, addr, gwOpts{secret: standPassword, cfg: func(c *redisv1.Config) { c.TlsMode = "verify-full" }})
	require.Error(t, goRedis(t, bad.addr, 2).Ping(context.Background()).Err(), "the stand's certificate is not trusted without its CA")
}
