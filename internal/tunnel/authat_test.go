package tunnel

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// AuthenticateUser answers when it authenticated the user, by the server's
// clock; StartSession hands the time the gateway sends back to the session
// domain, and none as zero (an older gateway).
func TestAuthenticatedAtRoundTrip(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	alice := User{ID: uuid.New(), Login: "alice"}
	b.f.with(func(f *fake) {
		f.users["login:alice"] = alice
		f.owned, f.ownedType = true, "ssh"
	})

	before := time.Now()
	resp, err := g.client.AuthenticateUser(ctx, connect.NewRequest(&gatewayv1.AuthenticateUserRequest{
		By: &gatewayv1.AuthenticateUserRequest_Login{Login: "alice"}, ClientIp: "10.0.0.1"}))
	if err != nil {
		t.Fatal(err)
	}
	at := resp.Msg.GetAuthenticatedAt()
	if at == nil || at.AsTime().Before(before) || at.AsTime().After(time.Now()) {
		t.Fatalf("authenticated_at %v, want the time of the call", at)
	}

	start := func(at *timestamppb.Timestamp) {
		t.Helper()
		if _, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: alice.ID.String(),
			ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "terminal", AuthenticatedAt: at})); err != nil {
			t.Fatal(err)
		}
	}
	start(at)
	start(nil)
	b.f.with(func(f *fake) {
		if len(f.starts) != 2 || !f.starts[0].AuthAt.Equal(at.AsTime()) || !f.starts[1].AuthAt.IsZero() {
			t.Fatalf("Start auth times %v and %v, want %v and zero", f.starts[0].AuthAt, f.starts[1].AuthAt, at.AsTime())
		}
	})
}
