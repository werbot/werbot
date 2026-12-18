package gateway

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
)

// HTTPIdleTimeout is the idle timeout of an http session whose resource sets
// none.
const HTTPIdleTimeout = time.Hour

// Causes a front cancels the context of an http session with: the user
// logged out (end reason "logout"), or the app session ended on the server
// (end reason "access_revoked").
var (
	ErrLogout          error = endCause("logout")
	ErrAppSessionEnded error = causeRevoked
)

// AppSession is what the server knows of an app session token: the session,
// its user, the resource it was opened for and when it ends.
type AppSession struct {
	ID         uuid.UUID
	User       User
	ResourceID uuid.UUID
	Expires    time.Time
}

// appControl is the part of the control plane that checks app sessions; a
// control plane without it refuses every http session.
type appControl interface {
	CheckAppSession(ctx context.Context, tokenHash [32]byte, ip netip.Addr) (AppSession, error)
}

// HTTPSession is the http side of a KindHTTP session. The front serves the
// requests of its token with Handler once Ready is closed.
type HTTPSession struct {
	Token   string        // the app session token; never logged
	Expires time.Time     // app_session.expires_at
	Ready   chan struct{} // closed by Run when Handler is set, or on any exit of Run without one
	Handler http.Handler  // read after <-Ready; nil: the session did not start

	once sync.Once
}

// markReady closes Ready, once; Run calls it on every exit, so a front
// waiting on it never waits for a session that did not start.
func (h *HTTPSession) markReady() {
	if h != nil {
		h.once.Do(func() { close(h.Ready) })
	}
}

// HTTPConnector is a Connector that serves KindHTTP: Handler returns the
// handler of the session's requests. A handler that is an io.Closer is
// closed by Run before the session ends.
type HTTPConnector interface {
	Handler(ctx context.Context, s *Session) (http.Handler, error)
}
