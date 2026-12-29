package orglife

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	// connectPrefix is the start of every Connect path, of the core and of modules.
	connectPrefix = "/werbot."
	exportsPath   = "/api/exports/"
)

// gate is the handler of Gate.
type gate struct {
	next     http.Handler
	mutating map[string]bool
	frozen   func(ctx context.Context, orgID uuid.UUID) bool
	logger   *slog.Logger
	errw     *connect.ErrorWriter
}

// Gate stands behind identity.Middleware and in front of every route: the core
// procedures, those of modules, which run no interceptor of the core, and plain
// paths. It serves next only what the state of the caller's organization allows
// (procedures, classify):
//
//   - suspended: reading, and the start and the download of an export;
//   - blocked: nothing but the portal of the payments, and that to an owner;
//   - pending deletion: as suspended to an owner, and the restore; nothing to others;
//   - from the begin of the purge: nothing;
//   - active with a frozen plan: reading, exports, access, what only takes access
//     away and the deletion of the organization, no other settings.
//
// In a suspended organization and with a frozen plan an owner can still change one
// setting (leave). GuardSettings among the interceptors of SettingsService lets it
// through; without it nobody is signed in there.
//
// The state is the one that identity read with the session of this request. A
// request without a principal passes: its handler finds the organization, if there
// is one, and checks it. A principal without an organization or with a state that
// is not known is refused as unavailable.
//
// mutating are the procedures of modules that change settings. frozen reports
// whether the plan of an organization is frozen, false when no plan is known; Gate
// asks only for what a frozen plan closes.
func Gate(next http.Handler, mutating map[string]bool, frozen func(ctx context.Context, orgID uuid.UUID) bool, logger *slog.Logger) http.Handler {
	return &gate{next: next, mutating: mutating, frozen: frozen, logger: logger, errw: connect.NewErrorWriter()}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := g.admit(r); err != nil {
		var left bool
		if r, left = leave(r, err); !left {
			g.refuse(w, r, err)
			return
		}
	}
	g.next.ServeHTTP(w, r)
}

// admit is nil or why the request is refused.
func (g *gate) admit(r *http.Request) error {
	p, signedIn := principal.From(r.Context())
	if !signedIn {
		return nil
	}
	where := classify(r.Method, r.URL.Path, g.mutating)
	if where&always != 0 {
		return nil
	}
	if p.OrgID == uuid.Nil {
		return errors.New("orglife: a principal without an organization")
	}
	if p.OrgState == orgstate.Active {
		if where&inFrozen == 0 && g.frozen(r.Context(), p.OrgID) {
			return orgstate.ErrFrozen
		}
		return nil
	}
	if where&openTo(p) != 0 {
		return nil
	}
	return orgstate.Check(p.OrgState, p.OrgState == principal.OrgPurging)
}

// openTo is what p may reach in an organization that is not active: 0 is nothing.
func openTo(p principal.Principal) served {
	switch {
	case p.OrgState == orgstate.Suspended:
		return inSuspended
	case p.OrgState == orgstate.Blocked && p.Role == principal.RoleOwner:
		return inBlocked
	case p.OrgState == orgstate.PendingDeletion && p.Role == principal.RoleOwner:
		return inPending
	}
	return 0
}

// refuse answers a Connect error (Connect, gRPC or gRPC-Web) on Connect paths and
// text otherwise: 403, but 409 for an export, whose page takes 403 for a second
// factor that is too old and asks for it.
func (g *gate) refuse(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusForbidden
	switch {
	case !errors.Is(err, apperr.ErrFailedPrecondition):
		g.logger.ErrorContext(r.Context(), "state of the organization unknown, request refused", "err", err)
		err, status = apperr.ErrUnavailable, http.StatusServiceUnavailable
	case strings.HasPrefix(r.URL.Path, exportsPath):
		status = http.StatusConflict
	}
	if strings.HasPrefix(r.URL.Path, connectPrefix) {
		_ = g.errw.Write(w, r, apperr.ToConnect(err))
		return
	}
	http.Error(w, err.Error(), status)
}
