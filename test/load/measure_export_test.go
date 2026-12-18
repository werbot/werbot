//go:build load

package load_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/test/load"
)

// TestLoadHelpers uses the helpers as another module's load tests do (EE L7):
// go test -tags load -short -run LoadHelpers ./test/load/
func TestLoadHelpers(t *testing.T) {
	d := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	assert.Equal(t, 99*time.Millisecond, load.P99(d), "nearest rank: ceil(0.99*100) = 99")
	assert.Equal(t, 50*time.Millisecond, load.P50(d), "nearest rank: ceil(0.5*100) = 50")
	assert.Equal(t, int64(840_000_000), load.GatewayBudget(2500)) // 10 §10.1
	assert.Equal(t, int64(300_000_000+64_000*202), load.ServerBudget(202))

	direct := func() time.Duration { return time.Millisecond }
	proxied := func() time.Duration { return 3 * time.Millisecond }
	added50, added99, attempt := load.Overhead(t, direct, proxied, 10, 0, 5*time.Millisecond)
	assert.Equal(t, 2*time.Millisecond, added50)
	assert.Equal(t, 2*time.Millisecond, added99)
	assert.Equal(t, 1, attempt, "within budget at the first attempt")
}

// TestLoadDialHelpers: ProcRSS refuses a pid that is not running; DialPG
// connects over the given dialer as user to database app and answers a
// password request with pass.
func TestLoadDialHelpers(t *testing.T) {
	_, err := load.ProcRSS(0)
	assert.EqualError(t, err, "pid 0: not running")

	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	got := make(chan map[string]string, 1)
	go func() { got <- fakeLogin(server) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = load.DialPG(ctx, func(context.Context) (net.Conn, error) { return client, nil }, "bob", "s3cret")
	require.ErrorContains(t, err, "refused by the fake")
	assert.Equal(t, map[string]string{"user": "bob", "database": "app", "password": "s3cret"}, <-got)
}

// fakeLogin reads the startup message on c, asks for a cleartext password,
// reads it and refuses the login; it returns what the client sent.
func fakeLogin(c net.Conn) map[string]string {
	out := map[string]string{}
	b := pgproto3.NewBackend(c, c)
	if m, err := b.ReceiveStartupMessage(); err == nil {
		if s, ok := m.(*pgproto3.StartupMessage); ok {
			out["user"], out["database"] = s.Parameters["user"], s.Parameters["database"]
		}
	}
	b.Send(&pgproto3.AuthenticationCleartextPassword{})
	if b.Flush() != nil || b.SetAuthType(pgproto3.AuthTypeCleartextPassword) != nil {
		return out
	}
	if m, err := b.Receive(); err == nil {
		if p, ok := m.(*pgproto3.PasswordMessage); ok {
			out["password"] = p.Password
		}
	}
	b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "refused by the fake"})
	_ = b.Flush()
	return out
}
