package supportaccess

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	// accessCheck is how old the last look at the access may be when a part of the
	// body has arrived or a part of the answer is about to leave. A shorter request
	// needs no look of its own: identity has just read the membership.
	accessCheck = 100 * time.Millisecond

	// writeSize is the most that goes to the client after one look.
	writeSize = 32 << 10
)

// errEnded answers a request that is still open when the access ends, as identity
// answers a new one.
var errEnded = errors.New("unauthenticated")

// Left returns how long the support access of p still lasts, zero once it has ended.
type Left func(ctx context.Context, p principal.Principal) (time.Duration, error)

// exchange is one request and its answer. The client decides how long both take, so the
// access of support, or the sign-in of anybody (Recheck), is looked at again on the way:
// after its end no body reaches a handler and, of support, no answer the client. A
// request that only waits costs nothing, and nothing runs beside it.
type exchange struct {
	http.ResponseWriter
	left    func() (time.Duration, error)
	every   time.Duration // how old the last look may be; 0 is accessCheck
	before  http.Header   // the headers from before the handler
	started bool          // the header of the answer has been sent
	answers bool          // only the body needs a look: the answer leaves (mayAnswer)

	mu   sync.Mutex // the body may be read while the answer is written
	last time.Time
	over error // why the exchange has ended before its time
}

// serve serves r by next while the access of p lasts.
func (g *gate) serve(w http.ResponseWriter, r *http.Request, p principal.Principal) {
	e := &exchange{ResponseWriter: w, before: w.Header().Clone(), last: time.Now(),
		answers: r.URL.Path == werbotv1connect.SupportAccessServiceEndAccessProcedure,
		left:    func() (time.Duration, error) { return g.left(r.Context(), p) }}
	body := r.WithContext(r.Context())
	body.Body = watchedBody{r.Body, e}
	next, err := g.admit(body, p)
	if err == nil {
		next.ServeHTTP(e, body)
	}
	g.finish(w, r, e, err)
}

// finish answers what e has cut, or what was refused with err before a handler.
func (g *gate) finish(w http.ResponseWriter, r *http.Request, e *exchange, err error) {
	switch {
	case e.over != nil && e.started:
		panic(http.ErrAbortHandler) // so that the client does not take the part for the whole
	case e.over != nil:
		clear(w.Header())
		maps.Copy(w.Header(), e.before)
		g.refuse(w, r, e.over)
	case err != nil:
		g.refuse(w, r, err)
	}
}

// check is nil while the access lasts. One that cannot be read has ended.
func (e *exchange) check() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.over != nil || now.Sub(e.last) < cmp.Or(e.every, accessCheck) {
		return e.over
	}
	e.last = now
	left, err := e.left()
	if err == nil && left <= 0 {
		err = errEnded
	}
	e.over = err
	return err
}

// mayAnswer is check before a part of the answer leaves. The person who has ended the
// own access hears that it worked: the answer of EndAccess has the own request and
// nothing else. Its body is looked at as every other one, and so is that of a member.
func (e *exchange) mayAnswer() error {
	if !e.answers {
		return e.check()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.over
}

func (e *exchange) WriteHeader(status int) {
	// An upgrade has just been let through by Unwrap. Refused here, the connection
	// would be taken all the same.
	if status == http.StatusSwitchingProtocols || e.mayAnswer() == nil {
		e.started = true
		e.ResponseWriter.WriteHeader(status)
	}
}

func (e *exchange) Write(b []byte) (n int, err error) {
	if !e.started {
		e.WriteHeader(http.StatusOK)
	}
	for part := range slices.Chunk(b, writeSize) {
		if err := e.mayAnswer(); err != nil {
			return n, err
		}
		m, err := e.ResponseWriter.Write(part)
		if n += m; err != nil {
			return n, err
		}
	}
	return n, nil
}

// Flush is for gRPC, which asks for an http.Flusher.
func (e *exchange) Flush() {
	if !e.started {
		e.WriteHeader(http.StatusOK)
	}
	if e.started {
		_ = http.NewResponseController(e.ResponseWriter).Flush()
	}
}

// Unwrap lets a WebSocket take the connection while the access lasts: the relay and the
// gateway end those of support themselves.
func (e *exchange) Unwrap() http.ResponseWriter {
	if e.mayAnswer() != nil {
		return nil
	}
	return e.ResponseWriter
}

// watchedBody is the body of an exchange.
type watchedBody struct {
	io.ReadCloser
	e *exchange
}

func (b watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err // no handler gets a whole body any more, so there is nothing to look at
	}
	if over := b.e.check(); over != nil {
		return 0, over
	}
	return n, err
}
