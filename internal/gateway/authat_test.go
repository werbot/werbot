package gateway

import (
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// The server's authentication time travels from AuthenticateUser to the
// user, from the connection's handshake user (else the request's) to
// StartSession; an unknown time is not sent.
func TestAuthAtReachesStartSession(t *testing.T) {
	handshake, later := time.Now().Add(-time.Minute).UTC(), time.Now().UTC()
	u, err := userOf(&gatewayv1.AuthenticateUserResponse{UserId: testUserID.String(), AuthenticatedAt: timestamppb.New(later)})
	require.NoError(t, err)
	assert.True(t, u.AuthAt.Equal(later))

	r := OpenRequest{Front: "ssh", Handshake: &Handshake{User: User{ID: testUserID, AuthAt: handshake}}}
	assert.True(t, startOf(u, r).AuthAt.Equal(handshake), "a channel of an older connection keeps its handshake's time")
	r.Handshake = nil
	assert.True(t, startOf(u, r).AuthAt.Equal(later), "no handshake: the request's authentication")

	f := &agentTunnel{}
	c := newAgentTunnel(t, f)
	ip := netip.MustParseAddr("192.0.2.7")
	for _, at := range []time.Time{handshake, {}} {
		_, err := c.StartSession(t.Context(), testUserID, uuid.New(), ip, KindTerminal, "", "", nil, nil, startArgs{AuthAt: at})
		require.NoError(t, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.True(t, f.starts[0].GetAuthenticatedAt().AsTime().Equal(handshake))
	assert.Nil(t, f.starts[1].GetAuthenticatedAt(), "unknown: not sent")
}
