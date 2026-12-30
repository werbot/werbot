package app

import (
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway"
)

func TestSetCredentialRejectsTCP(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, _, _ := s.org(t, "owner")
	r, err := s.res.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: "tcp1", Type: "tcp", ConfigJson: `{"host":"db","ports":[{"port":5432}]}`}))
	require.NoError(t, err)

	_, err = s.res.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: r.Msg.GetResource().GetId(), Kind: "password", Value: []byte("x")}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// The protocol connectors that pass their output through the session's
// filter are marked FiltersOutput; the raw byte streams are not, so a
// filtered session of them is refused (Ruling C10). Here, where the binary
// registers every real connector (connectors.go).
func TestProtocolConnectorsMarked(t *testing.T) {
	for typ, marked := range map[string]bool{
		"postgres": true, "mysql": true, "mongodb": true, "elasticsearch": true, "mcp": true, "site": true, "kubernetes": true,
		"redis": false, "tcp": false, "udp": false, "ssh": false, "telnet": false,
	} {
		c, ok := gateway.LookupConnector(typ)
		require.True(t, ok, "%s is registered", typ)
		_, filters := c.(gateway.FiltersOutput)
		require.Equal(t, marked, filters, typ)
	}
}
