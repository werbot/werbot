package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

func TestRequestTicketFlag(t *testing.T) {
	h, f := requestHarness(t)
	var created *werbotv1.CreateRequestRequest
	f.create = func(r *werbotv1.CreateRequestRequest) (*werbotv1.AccessRequest, error) {
		created = r
		return &werbotv1.AccessRequest{Id: "r1", Status: "approved", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}, nil
	}
	require.NoError(t, h.run("request", "db", "--reason", "deploy"))
	assert.Empty(t, created.GetTicket(), "no flag: no ticket")
	require.NoError(t, h.run("request", "db", "--reason", "deploy", "--ticket", "OPS-12"))
	assert.Equal(t, "OPS-12", created.GetTicket())
	assert.Equal(t, "deploy", created.GetReason())
}
