package oauth

import (
	"errors"
	"net/http"
)

// errNotRevoked: others held the CLI session during all tries to end it.
var errNotRevoked = errors.New("busy, the session has not been ended")

// busyAnswer makes 503 with Retry-After of the answer of op when the storage has set
// reqInfo.busy: to a client of /oauth/revoke that says that the token is still good
// (RFC 7009 §2.2.1). op knows 400, 401 and 500 only.
func busyAnswer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&busyWriter{w, requestInfo(r.Context())}, r)
	})
}

type busyWriter struct {
	http.ResponseWriter
	ri *reqInfo
}

func (w *busyWriter) WriteHeader(code int) {
	if w.ri.busy {
		w.Header().Set("Retry-After", "5")
		code = http.StatusServiceUnavailable
	}
	w.ResponseWriter.WriteHeader(code)
}
