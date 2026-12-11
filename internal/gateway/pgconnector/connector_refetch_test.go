package pgconnector

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// refreshTo is a RefreshCredential answering the password v; calls counts it.
func refreshTo(v string, calls *atomic.Int32) func(*proxy) {
	return func(p *proxy) {
		p.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) {
			calls.Add(1)
			return passwordSecret(v), nil
		}
	}
}

// A database refusing the session password gets one more login on a new
// connection with the refetched value; the same value is not tried again
// and the client gets the database's own 28P01.
func TestPGRefetchOnAuthFailure(t *testing.T) {
	cfg, secret := realPG(t)
	const stale = "werbot-stale-pw-31"

	var calls atomic.Int32
	p := serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret(stale), refreshTo(string(secret.Value), &calls))
	conn, err := pgconn.Connect(t.Context(), p.connectURL(cfg.GetDatabase()))
	require.NoError(t, err)
	rows, err := conn.Exec(t.Context(), "select 1").ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "1", string(rows[0].Rows[0][0]))
	require.NoError(t, conn.Close(t.Context()))
	assert.EqualValues(t, 1, calls.Load())
	assert.EqualValues(t, 2, p.dials.Load(), "the retry is a new connection")

	calls.Store(0)
	p = serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret(stale), refreshTo(stale, &calls))
	_, err = pgconn.Connect(t.Context(), p.connectURL(cfg.GetDatabase()))
	assert.Equal(t, "28P01", pgErr(t, err).Code)
	require.ErrorIs(t, p.serveErr(t), gateway.ErrTargetAuth)
	assert.EqualValues(t, 1, calls.Load())
	assert.EqualValues(t, 1, p.dials.Load(), "the same value is not tried again")
}

// refuseWith is a fake database answering every login with SQLSTATE code.
func refuseWith(t *testing.T, code string) *postgresv1.Config {
	t.Helper()
	db := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, _ *pgproto3.StartupMessage) {
		b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: "refused"})
		_ = b.Flush()
	})
	return &postgresv1.Config{Host: "127.0.0.1", Port: db.port, Database: "app", Username: "app", Sslmode: "disable"}
}

// Only the database's refusal of the credential is ErrTargetAuth and asks
// for a refetch; another database error or a network refusal is not.
func TestDBConnectorsMapTargetAuth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    string // the fake's SQLSTATE; "" dials nothing
		auth    bool
		dialErr error
	}{
		{name: "invalid password", code: "28P01", auth: true},
		{name: "invalid authorization", code: "28000", auth: true},
		{name: "unknown database", code: "3D000"},
		{name: "network refusal", dialErr: errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &postgresv1.Config{Host: "127.0.0.1", Port: 1, Database: "app", Username: "app", Sslmode: "disable"}
			if tc.code != "" {
				cfg = refuseWith(t, tc.code)
			}
			var calls atomic.Int32
			p := serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret("pw"), refreshTo("pw", &calls),
				func(p *proxy) { p.dialErr = tc.dialErr })
			_, err := pgconn.Connect(t.Context(), p.connectURL("app"))
			require.Error(t, err)
			serr := p.serveErr(t)
			require.Error(t, serr)
			assert.Equal(t, tc.auth, errors.Is(serr, gateway.ErrTargetAuth), serr)
			assert.Equal(t, tc.auth, calls.Load() == 1, "a refetch only for the target's refusal")
		})
	}
}
