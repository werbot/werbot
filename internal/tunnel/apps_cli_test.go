package tunnel

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// CheckAppSession names the CLI session behind an app session, so that a lock
// on it holds on the gateway; the app session of a browser has none.
func TestCheckAppSessionCLISession(t *testing.T) {
	cli, hash := uuid.New(), sha256.Sum256([]byte(appToken))
	fa := &fakeApps{ref: AppRef{ID: uuid.New(), ResourceID: uuid.New(), User: User{ID: uuid.New(), Login: "alice"},
		Binding: "cli:" + cli.String(), CLISessionID: &cli, ExpiresAt: time.Now().Add(time.Hour)}}
	g, _ := appBench(t, fa, &bytes.Buffer{})
	check := func() string {
		t.Helper()
		out, err := g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
		require.NoError(t, err)
		return out.Msg.GetCliSessionId()
	}
	assert.Equal(t, cli.String(), check())
	fa.ref.CLISessionID = nil
	assert.Empty(t, check())
}
