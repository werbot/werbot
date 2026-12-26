package oauth

import (
	"errors"
	"net/http"
)

// errNotRevoked: others held the CLI session during all tries to end it.
var errNotRevoked = errors.New("busy, the session has not been ended")

// busyAnswer puts answerBusy in the place of the answer of op when the storage has set
// reqInfo.busy: to a client of /oauth/revoke that says that the token is still good
// (RFC 7009 §2.2.1), to one of /oauth/token that its grant may be. op knows 400, 401 and 500
// only and calls a grant that could not be read a bad one.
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
		answerBusy(w.ResponseWriter)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write drops the body of op after answerBusy.
func (w *busyWriter) Write(b []byte) (int, error) {
	if w.ri.busy {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}
