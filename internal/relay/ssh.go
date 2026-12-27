package relay

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Opens of SSH relays allowed per client address within RelayOpenWindow: for
// each user with a token, and for all requests without one together.
const (
	RelayUserOpenLimit = 120
	RelayOpenLimit     = 30
	RelayOpenWindow    = time.Minute
)

var errNoClientIP = errors.New("no client address")

// Open opens the SSH input of the pool poolID for the client of p, like
// Terminal; the gateway authenticates the SSH client. The ticket carries the
// client address of ctx.
func (r *Relay) Open(ctx context.Context, p principal.Principal, poolID uuid.UUID) (Pipe, error) {
	return r.open(ctx, slot{slotSSH, p.UserID}, func(target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
		return r.tickets.CreateRelay(ctx, p, poolID, target)
	})
}

// SSHHandler serves GET /v1/ssh/{pool_id}: an SSH connection in the binary
// messages of a WebSocket. Only a Bearer token opens it, so the Origin does
// not matter. Before the upgrade it answers 401 without one, 429 over the rate
// limit or the plan's (Config.Admit), 503 when a check fails or the server is
// held (Config.Held), and the same 404 for every pool the caller cannot reach.
func (r *Relay) SSHHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.countOpen(w, req) {
			return
		}
		p, ok := tokenPrincipal(req.Context())
		if !ok {
			r.reject("auth")
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		if err := r.held(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable) // connectcli knows this text
			return
		}
		poolID, err := uuid.Parse(req.PathValue("pool_id"))
		if err != nil { // a pool that does not exist
			r.poolNotFound(w)
			return
		}
		if !r.admitted(w, req, p.OrgID) {
			return
		}
		defer r.leavePlace(p.OrgID)
		if !r.reachablePool(w, req, p, poolID) {
			return
		}
		r.serveWS(w, req, kindSSH, func(ctx context.Context) (Pipe, error) {
			return r.Open(ctx, p, poolID)
		})
	})
}

// tokenPrincipal is the principal of a CLI or run token; false for any other
// request. A run token is its sponsor's: it has the sponsor's UserID.
func tokenPrincipal(ctx context.Context) (principal.Principal, bool) {
	p, ok := principal.From(ctx)
	return p, ok && p.AuthMethod == principal.AuthMethodOAuth
}

// countOpen counts the open for the client's address, with a token for its
// user there, and reports whether it may go on; otherwise it answered.
func (r *Relay) countOpen(w http.ResponseWriter, req *http.Request) bool {
	ip := clientip.From(req.Context())
	if !ip.IsValid() { // the network rules would have nothing to decide on
		r.unavailable(w, errNoClientIP)
		return false
	}
	key, limit := "relay:"+ip.String(), RelayOpenLimit
	if p, ok := tokenPrincipal(req.Context()); ok {
		key, limit = key+":"+p.UserID.String(), RelayUserOpenLimit
	}
	ok, err := r.allow(req.Context(), key, limit)
	if err != nil {
		r.unavailable(w, err)
		return false
	}
	if !ok {
		r.reject("rate")
		w.Header().Set("Retry-After", strconv.Itoa(int(RelayOpenWindow.Seconds())))
		http.Error(w, "too many connections, try again later", http.StatusTooManyRequests)
	}
	return ok
}

// admitted takes a place of orgID under its plan for this request, which gives
// it back with leavePlace, and reports whether it did; otherwise it answered.
func (r *Relay) admitted(w http.ResponseWriter, req *http.Request, orgID uuid.UUID) bool {
	err := r.takePlace(req.Context(), orgID)
	switch {
	case errors.Is(err, sdk.ErrLimitReached):
		r.reject("plan_limit")
		// connectcli knows this text
		http.Error(w, sdk.ErrLimitReached.Error()+": "+string(sdk.LimitRelayConnections), http.StatusTooManyRequests)
	case err != nil:
		r.unavailable(w, err)
	}
	return err == nil
}

// takePlace counts one more live SSH relay of orgID on this replica unless the
// plan (Config.Admit) has no room for it: sdk.ErrLimitReached. Comparing and
// counting is one step, so opens at the same time do not exceed the limit.
func (r *Relay) takePlace(ctx context.Context, orgID uuid.UUID) error {
	var limit int64
	if r.cfg.Admit != nil {
		var err error
		if limit, err = r.cfg.Admit(ctx, orgID); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit > 0 && r.sshOrgs[orgID] >= limit {
		return sdk.ErrLimitReached
	}
	r.sshOrgs[orgID]++
	return nil
}

func (r *Relay) leavePlace(orgID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sshOrgs[orgID]--
	if r.sshOrgs[orgID] == 0 {
		delete(r.sshOrgs, orgID)
	}
}

// reachablePool reports whether the pool id admits p; otherwise it answered.
func (r *Relay) reachablePool(w http.ResponseWriter, req *http.Request, p principal.Principal, id uuid.UUID) bool {
	err := r.tickets.CheckRelay(req.Context(), p, id)
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		r.poolNotFound(w)
	case err != nil:
		r.unavailable(w, err)
	}
	return err == nil
}

// poolNotFound is the one answer for every pool the caller cannot reach.
func (r *Relay) poolNotFound(w http.ResponseWriter) {
	r.reject("not_found")
	http.Error(w, "not found", http.StatusNotFound)
}

func (r *Relay) unavailable(w http.ResponseWriter, err error) {
	r.log.Warn("relay: ssh open not checked", "error", err)
	http.Error(w, "try again later", http.StatusServiceUnavailable)
}
