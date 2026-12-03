package tunnel

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// refusingSessions refuses every session start with err.
type refusingSessions struct {
	Sessions
	err error
}

func (r refusingSessions) Start(context.Context, SessionStart) (uuid.UUID, error) {
	return uuid.Nil, r.err
}

// A start the server refuses as FailedPrecondition (an old gateway on a
// host_cert_required resource) is logged with the instance and the resource:
// the gateway's user sees only a denial. Other refusals keep the fail rules.
func TestStartSessionRefusalLogged(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   connect.Code
		logged bool
	}{
		{apperr.ErrFailedPrecondition, connect.CodeFailedPrecondition, true},
		{apperr.ErrNotFound, connect.CodeNotFound, false},
	} {
		var logs syncBuffer
		b := newBenchTLS(t, nil, nil, func(d *Deps) {
			d.Sessions = refusingSessions{d.Sessions, tc.err}
			d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		})
		b.f.with(func(f *fake) { f.owned, f.ownedType = true, "ssh" })
		g := b.instance(t, b.org, uuid.New())
		res := uuid.New()
		_, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: uuid.NewString(),
			ResourceId: res.String(), ClientIp: "10.1.2.3", Kind: "terminal"}))
		wantCode(t, err, tc.code, "")
		out := string(logs.bytes())
		logged := strings.Contains(out, "start session refused") && strings.Contains(out, "instance_id="+g.InstanceID.String()) &&
			strings.Contains(out, "resource_id="+res.String())
		if logged != tc.logged {
			t.Fatalf("%v: logged %v, want %v: %s", tc.err, logged, tc.logged, out)
		}
	}
}
