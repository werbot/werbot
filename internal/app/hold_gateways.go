package app

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
)

func errHeld() error {
	return connect.NewError(connect.CodeUnavailable, errors.New(heldText)) //nolint:staticcheck // people read it
}

// tunnel refuses every call of a gateway in a held server, before next looks up its
// certificate. The first use of a certificate changes the row of the gateway, and a
// renewed one is known only to the database that issued it, so a held server does
// neither: the gateway keeps the certificate it has and tries again.
func (h *hold) tunnel(next http.Handler) http.Handler {
	refusal := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.held() {
			_ = refusal.Write(w, r, errHeld()) // the gateway is gone
			return
		}
		next.ServeHTTP(w, r)
	})
}

// enroll refuses new gateways in a held server and spends no join token, except for
// the embedded gateway of this process, which nothing else knows.
func (h *hold) enroll(gws *inventory.Gateways) connect.HandlerOption {
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			m, _ := req.Any().(*werbotv1.EnrollRequest)
			if h.held() && !gws.IsSystemToken(m.GetJoinToken()) {
				return nil, errHeld()
			}
			return next(ctx, req)
		}
	}))
}
