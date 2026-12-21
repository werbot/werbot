package httpserver

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// CloseLimit is the time a stream has from its close until its handler
// returned: then the stream is reset, and only this stream. It is a fixed time,
// also for a peer that reads: in it the peer must take the frame being written
// (up to 32 KiB) and the close frame. Only a close starts it: an open stream may
// be read as slowly as the peer likes. A close that crosses two server replicas
// waits at most twice, which has to fit into the 5s a stopping relay
// (internal/relay) gives its server.
const CloseLimit = 2 * time.Second

type writerKey struct{}

// KeepWriter puts the response writer into the request's context for
// CloseLimiter: a connect handler gets no other way to its deadlines.
func KeepWriter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), writerKey{}, w)))
	})
}

// CloseLimiter returns the function that starts the CloseLimit of the HTTP/2
// stream of ctx, whose request passed KeepWriter; a write that is blocked then
// fails. Only its first call does something, and that one must come before the
// handler returned: the response writer must not be used later.
func CloseLimiter(ctx context.Context) func() {
	w, _ := ctx.Value(writerKey{}).(http.ResponseWriter)
	return sync.OnceFunc(func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(CloseLimit))
	})
}
