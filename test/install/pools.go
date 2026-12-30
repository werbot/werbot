//go:build install

package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// pool is a gateway pool and one join token of it.
type pool struct {
	id, token, tokenID string
}

// newPool creates a pool called name and a one-use token of an hour.
func (s *stand) newPool(t testing.TB, name string) pool {
	t.Helper()
	ctx := context.Background()
	gw, err := s.api.Gateways.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: name}))
	require.NoError(t, err)
	p := pool{id: gw.Msg.GetGateway().GetId()}
	p.token, p.tokenID = s.newToken(t, p.id)
	return p
}

// newToken creates a one-use token of an hour for the pool and returns it with its id.
func (s *stand) newToken(t testing.TB, poolID string) (token, id string) {
	t.Helper()
	res, err := s.api.Gateways.CreateJoinToken(context.Background(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{
		GatewayId: poolID, MaxUses: 1, ExpiresIn: durationHour,
	}))
	require.NoError(t, err)
	return res.Msg.GetToken(), res.Msg.GetId()
}

// hostToken creates a host token (wht_) of one use and an hour.
func (s *stand) hostToken(t testing.TB, name string) string {
	t.Helper()
	res, err := s.api.Hosts.CreateJoinToken(context.Background(), connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{
		Name: name, MaxUses: 1, ExpiresIn: durationHour,
	}))
	require.NoError(t, err)
	return res.Msg.GetToken()
}

// tokenUses is how often the token has been spent.
func (s *stand) tokenUses(t testing.TB, poolID, tokenID string) int32 {
	t.Helper()
	res, err := s.api.Gateways.ListJoinTokens(context.Background(), connect.NewRequest(&werbotv1.ListJoinTokensRequest{GatewayId: poolID}))
	require.NoError(t, err)
	for _, tok := range res.Msg.GetTokens() {
		if tok.GetId() == tokenID {
			return tok.GetUses()
		}
	}
	require.Failf(t, "token not listed", "pool %s token %s", poolID, tokenID)
	return 0
}

// pool returns the pool as the API lists it.
func (s *stand) pool(t testing.TB, id string) *werbotv1.Gateway {
	t.Helper()
	res, err := s.api.Gateways.ListGateways(context.Background(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	for _, g := range res.Msg.GetGateways() {
		if g.GetId() == id {
			return g
		}
	}
	require.Failf(t, "pool not listed", "pool %s", id)
	return nil
}

// waitOnline waits (unitWait) until the instance of the machine host in the pool is online and of version.
func (s *stand) waitOnline(t testing.TB, poolID, host, version string) {
	t.Helper()
	within(t, unitWait, "the instance of "+host+" is online with version "+version, func() error {
		for _, in := range s.pool(t, poolID).GetInstances() {
			if in.GetHostname() == host {
				if !in.GetOnline() || in.GetVersion() != version {
					return fmt.Errorf("online %v, version %q", in.GetOnline(), in.GetVersion())
				}
				return nil
			}
		}
		return errors.New("no instance")
	})
}

// script is install.sh as the stand serves it.
func (s *stand) script(t testing.TB) []byte {
	t.Helper()
	res, err := http.Get(s.url() + "/install.sh")
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode)
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return b
}
