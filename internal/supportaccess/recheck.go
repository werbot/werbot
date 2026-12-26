package supportaccess

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// signInCheck is how old the last look at a sign-in may be when a part of the body
// arrives. A body that is quicker costs no query.
const signInCheck = time.Second

// Recheck looks at the sign-in of a request again while its body arrives. It stands
// directly behind identity.Middleware, in front of the gates. again reads the sign-in:
// apperr.ErrUnauthenticated when it, or a right of it, is no longer what the context
// holds. Then no handler gets the rest of the body, so the call does not run, and the
// answer is 401. The answer of a call that has run leaves as it is.
func Recheck(next http.Handler, again func(r *http.Request) error, logger *slog.Logger) http.Handler {
	g := &gate{logger: logger, errw: connect.NewErrorWriter()}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, signedIn := principal.From(r.Context()); !signedIn || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		e := &exchange{ResponseWriter: w, before: w.Header().Clone(), last: time.Now(), every: signInCheck, answers: true,
			left: func() (time.Duration, error) {
				err := again(r)
				if errors.Is(err, apperr.ErrUnauthenticated) {
					return 0, nil
				}
				return 1, err
			}}
		body := r.WithContext(r.Context())
		body.Body = watchedBody{r.Body, e}
		next.ServeHTTP(e, body)
		g.finish(w, r, e, nil)
	})
}
