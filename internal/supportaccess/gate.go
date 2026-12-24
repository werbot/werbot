// Package supportaccess decides what a person of support may do in an organization
// whose owner let them in for a short time.
package supportaccess

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// connectPrefix is the start of every Connect path, of the core and of modules.
const connectPrefix = "/werbot."

// errRefused is the one answer to what is closed. It does not say why, nor whether
// the method or the object exists.
var errRefused = errors.New("not allowed for support access")

// Sees returns the session whose recording p asks for by the name file, when there is
// one with that name that p may see.
type Sees func(ctx context.Context, p principal.Principal, file string) (session uuid.UUID, err error)

// gate is the handler of Gate.
type gate struct {
	mux    *http.ServeMux
	open   map[string]bool
	sees   Sees
	left   Left
	pool   *pgxpool.Pool
	logger *slog.Logger
	errw   *connect.ErrorWriter
}

// Gate stands in front of mux, behind orglife.Gate, and serves a temporary member
// of support only what somebody decided about (procedures, paths, open). Everybody
// else passes without a query.
//
// The order is: who asks (identity.Middleware), the state of the organization
// (orglife.Gate), this gate, then the second factor, the role and the request, which
// the interceptors and handlers of mux check. So an event about a view or a test is
// written only for a request that the state allows, and a closed method answers the
// same with and without a fresh second factor.
//
// A request that outlasts the access is cut (exchange).
//
// open are the procedures of modules with the option support.
func Gate(mux *http.ServeMux, open map[string]bool, sees Sees, left Left, pool *pgxpool.Pool, logger *slog.Logger) http.Handler {
	return &gate{mux: mux, open: open, sees: sees, left: left, pool: pool, logger: logger, errw: connect.NewErrorWriter()}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, _ := principal.From(r.Context())
	if p.SupportRequestID == nil {
		g.mux.ServeHTTP(w, r)
		return
	}
	g.serve(w, r, p)
}

// admit returns what serves r for support, or why it is refused.
func (g *gate) admit(r *http.Request, p principal.Principal) (http.Handler, error) {
	if p.IsAgent() { // support works in person
		return nil, errRefused
	}
	switch classify(g.mux, g.open, r) {
	case opened:
		return g.mux, nil
	case own:
		// The role member also drops a second factor that only admins need: the switch
		// into the organization has asked for one.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.Role = principal.RoleMember
			g.mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), p)))
		}), nil
	case tested:
		return g.testConnection(r, p)
	case recorded:
		if err := g.approved(r.Context(), p); err != nil {
			return nil, err
		}
		return g.mux, g.recordView(r, p)
	case watched:
		return g.mux, g.approved(r.Context(), p)
	}
	return nil, errRefused
}

// refuse answers a Connect error on Connect paths and text otherwise. An error of
// the gate itself, such as one of the database, is unavailable; it is logged unless it
// comes from a client that has left.
func (g *gate) refuse(w http.ResponseWriter, r *http.Request, err error) {
	code, status := connect.CodePermissionDenied, http.StatusForbidden
	switch {
	case errors.Is(err, errRefused):
	case errors.Is(err, errEnded):
		code, status = connect.CodeUnauthenticated, http.StatusUnauthorized
	case errors.Is(err, apperr.ErrNotFound):
		code, status = connect.CodeNotFound, http.StatusNotFound
	case errors.Is(err, apperr.ErrResourceExhausted):
		code, status = connect.CodeResourceExhausted, http.StatusTooManyRequests
	default:
		if r.Context().Err() == nil {
			g.logger.ErrorContext(r.Context(), "request of support access refused", "err", err)
		}
		code, status, err = connect.CodeUnavailable, http.StatusServiceUnavailable, apperr.ErrUnavailable
	}
	if strings.HasPrefix(r.URL.Path, connectPrefix) {
		_ = g.errw.Write(w, r, connect.NewError(code, err))
		return
	}
	http.Error(w, err.Error(), status)
}
