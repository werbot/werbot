package gateway

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
)

// HTTPIdleTimeout is the idle timeout of an http session whose resource sets
// none.
const HTTPIdleTimeout = time.Hour

// ApprovalMark names the approval an answer of the gateway asks for or was
// refused by, for a client that gets no body (HEAD). It counts only beside
// AnswerMark.
const ApprovalMark = "Werbot-Approval"

// Causes a front cancels the context of an http session with: the user
// logged out (end reason "logout"), or the app session ended on the server
// (end reason "access_revoked").
var (
	ErrLogout          error = endCause("logout")
	ErrAppSessionEnded error = causeRevoked
)

// ErrNoAppSession is a token the server has no live app session for (NotFound
// on CheckAppSession: logged out, terminated, expired, never issued, issued
// for another pool or organization, a disabled member, or an agent run that
// may no longer act). An
// open refused with it also wraps ErrDenied; the https front asks for a
// login instead of answering 403.
var ErrNoAppSession = errors.New("no live app session")

// AppSession is what the server knows of an app session token: the session,
// its user, the resource it was opened for and the CLI session it came from
// (uuid.Nil: a browser session).
type AppSession struct {
	ID           uuid.UUID
	User         User
	ResourceID   uuid.UUID
	CLISessionID uuid.UUID
}

// HTTPSession is the http side of a KindHTTP session. The front serves the
// requests of its token with Handler once Ready is closed.
type HTTPSession struct {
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
