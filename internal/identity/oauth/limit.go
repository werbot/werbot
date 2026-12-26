package oauth

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/rate"
)

// TokenPerIP is how many POST /oauth/token one client IP makes per minute
// (every grant, the agent token exchange included); DevicePollInterval is the
// shortest gap between polls of one pending device code (else slow_down).
// ApprovalsPerUser is how many sign-ins and new agent profiles one user approves
// per minute, together: a script that makes the profiles of many agents stays
// below it, and the end of a support access, which waits for the lock of each
// (lockCaller), still comes at once.
const (
	TokenPerIP         = 60
	DevicePollInterval = 5 * time.Second
	ApprovalsPerUser   = 300
)

// tokenWait is how long POST /oauth/token may take with all its tries. The access token and the
// ID token are signed after that, each within SignTimeout in a key store: 25 s in all, less than
// the 30 s that the CLI waits (clientauth), so it hears that it can send the request again.
const tokenWait = 25*time.Second - 2*keystore.SignTimeout

// limitToken counts POST /oauth/token per client IP before op: past
// TokenPerIP in a minute it answers 429 with Retry-After: 60, and a rate
// store error lets nobody pass (refuseUncounted). It also ends the request after tokenWait.
// Other requests pass uncounted.
func limitToken(pool *pgxpool.Pool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), tokenWait)
		defer cancel()
		ok, err := rate.Allow(ctx, pool, "token:ip:"+clientip.From(r.Context()).String(), TokenPerIP, time.Minute)
		switch {
		case err != nil:
			slog.ErrorContext(ctx, "oauth: token rate limit", "err", err)
			refuseUncounted(w, r, err)
		case !ok:
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusTooManyRequests, "too_many_requests")
		default:
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}

// refuseUncounted refuses a token request that err kept from being counted: without a database
// it asks for another try, a device that polls in the only words that do not end its polling.
func refuseUncounted(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case !databaseAway(err):
		writeError(w, http.StatusInternalServerError, "server_error")
	case r.PostForm.Get("grant_type") == string(oidc.GrantTypeDeviceCode):
		writeError(w, http.StatusBadRequest, "slow_down")
	default:
		answerBusy(w)
	}
}

// limitApproval counts an approval of userID, before the transaction that locks the
// user (lockCaller). Past ApprovalsPerUser in a minute it is
// apperr.ErrResourceExhausted; a rate store error refuses too (fail-closed).
func (p *Provider) limitApproval(ctx context.Context, userID uuid.UUID) error {
	ok, err := rate.Allow(ctx, p.pool, "approve:"+userID.String(), ApprovalsPerUser, time.Minute)
	if err == nil && !ok {
		err = apperr.ErrResourceExhausted
	}
	return err
}

// writeError writes an OAuth error body {"error": code} with status.
func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
}
