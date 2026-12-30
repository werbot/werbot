package pgconnector

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
)

// pingedDB is a database whose notice right after each login makes connect
// send its ping. It never answers one of user silent, and tells pinged of it.
func pingedDB(t *testing.T, silent string) (cfg *postgresv1.Config, pinged chan struct{}) {
	t.Helper()
	pinged = make(chan struct{}, 1)
	f := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, sm *pgproto3.StartupMessage) {
		if !fakeLogin(b, &pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "hello"}) {
			return
		}
		if sm.Parameters["user"] != silent {
			answerQueries(b)
			return
		}
		if _, err := b.Receive(); err == nil {
			pinged <- struct{}{}
			_, _ = b.Receive() // until the gateway closes
		}
	})
	return &postgresv1.Config{Host: "127.0.0.1", Port: f.port, Database: "main", Username: "app", AgentUsername: "agent", Sslmode: "disable"}, pinged
}

// The connection of an approved write has the limit of the login, and the
// session of the agent goes on after it.
func TestConnectTimeoutApprovedWrite(t *testing.T) {
	warm(t)
	prev := connectTimeout
	connectTimeout = 300 * time.Millisecond
	t.Cleanup(func() { connectTimeout = prev })
	cfg, pinged := pingedDB(t, "app")
	p, _ := agentProxy(t, cfg, passwordSecret("ro-secret"), passwordSecret("rw-secret"))
	conn := clientOf(t, p, "main", nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := conn.Exec(ctx, update).ReadAll()
	e := pgErr(t, err)
	assert.Equal(t, "08006", e.Code)
	assert.Equal(t, "werbot: approved write: connection to pg-test failed", e.Message)
	assert.Len(t, pinged, 1, "control: the login was over")
	assert.Equal(t, "1", value(t, conn, "select 1"))
}

// The end of the session ends the wait at once.
func TestConnectEndsWithSession(t *testing.T) {
	cfg, pinged := pingedDB(t, "app")
	pc, err := dialConfig(cfg, passwordSecret(marker), "app", nil, "main", probeDial)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := connect(ctx, pc)
		done <- err
	}()
	<-pinged
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("connect still waits")
	}
}
