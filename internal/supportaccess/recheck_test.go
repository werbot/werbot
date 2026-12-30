package supportaccess

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// slowParts gives one part of the body after each pause, and its end after one more; at
// tells how many are gone.
type slowParts struct {
	parts []string
	pause time.Duration
	at    func(gone int)
	gone  int
}

func (s *slowParts) Read(p []byte) (int, error) {
	time.Sleep(s.pause)
	s.gone++
	s.at(s.gone)
	if s.gone > len(s.parts) {
		return 0, io.EOF
	}
	return copy(p, s.parts[s.gone-1]), nil
}

// TestRecheckBody: a call does not run when its sign-in has ended, or cannot be read,
// while its body arrived for more than a second. A quick body and one without a sign-in
// are not looked at, a slow one at most once a second, and the answer of a call that has
// run leaves without a look.
func TestRecheckBody(t *testing.T) {
	_, admin := people()
	ten := strings.Split("0123456789", "")
	for _, c := range []struct {
		name   string
		person principal.Principal
		pause  time.Duration
		ends   int // the part before which the sign-in ends, 11 for the end; 0: it lasts
		err    error
		looks  int
		status int
	}{
		{"quick", admin, 90 * time.Millisecond, 5, nil, 0, http.StatusOK},
		{"slow", admin, 300 * time.Millisecond, 0, nil, 2, http.StatusOK},
		{"slower", admin, 2 * time.Second, 0, nil, 11, http.StatusOK},
		{"ends", admin, 300 * time.Millisecond, 5, nil, 2, http.StatusUnauthorized},
		{"ends before the last part", admin, 2 * time.Second, 10, nil, 10, http.StatusUnauthorized},
		{"ends before the end alone", admin, 2 * time.Second, 11, nil, 11, http.StatusUnauthorized},
		{"cannot be read", admin, 300 * time.Millisecond, 5, errors.New("database"), 2, http.StatusServiceUnavailable},
		{"nobody", principal.Principal{}, 2 * time.Second, 1, nil, 0, http.StatusOK},
	} {
		synctest.Test(t, func(t *testing.T) {
			looks, ran, ended := 0, false, false
			again := func(*http.Request) error {
				if looks++; ended {
					return cmp.Or(c.err, fmt.Errorf("session: %w", apperr.ErrUnauthenticated))
				}
				return nil
			}
			h := Recheck(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					w.Header().Set("X-Of", "the handler")
					http.Error(w, "a bad body", http.StatusBadRequest)
					return
				}
				ran = string(b) == "0123456789"
				time.Sleep(time.Hour)
				ended = true
				_, _ = io.WriteString(w, "done")
			}), again, slog.New(slog.DiscardHandler))
			ctx := context.Background()
			if c.person.Role != "" {
				ctx = principal.With(ctx, c.person)
			}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", &slowParts{parts: ten, pause: c.pause,
				at: func(gone int) { ended = ended || gone == c.ends }}))
			assert.Equal(t, c.status, res.Code, c.name)
			assert.Equal(t, c.status == http.StatusOK, ran, "%s: the call", c.name)
			assert.Equal(t, c.looks, looks, c.name)
			assert.Empty(t, res.Header().Get("X-Of"), c.name)
			if c.status == http.StatusOK {
				assert.Equal(t, "done", res.Body.String(), c.name)
			}
		})
	}
}

// TestRecheckNoBody: a request without a body, such as one for a WebSocket, keeps its
// writer.
func TestRecheckNoBody(t *testing.T) {
	_, admin := people()
	var got http.ResponseWriter
	res := httptest.NewRecorder()
	Recheck(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { got = w }), nil, slog.New(slog.DiscardHandler)).ServeHTTP(res,
		httptest.NewRequestWithContext(principal.With(t.Context(), admin), http.MethodGet, "/", http.NoBody))
	assert.Same(t, res, got)
}

// brokenBody is a body whose rest does not come in time.
type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) {
	time.Sleep(2 * signInCheck)
	return 0, os.ErrDeadlineExceeded
}

// TestRecheckBrokenBody: when the server has cut a slow body, the handler learns it and
// says so. The sign-in is not looked at: over HTTP/1.1 the context has ended with the body.
func TestRecheckBrokenBody(t *testing.T) {
	staff, admin := people()
	synctest.Test(t, func(t *testing.T) {
		read := func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			http.Error(w, "too late", http.StatusRequestTimeout)
		}
		looks := 0
		again := func(*http.Request) error { looks++; return context.Canceled }
		res := httptest.NewRecorder()
		Recheck(http.HandlerFunc(read), again, slog.New(slog.DiscardHandler)).ServeHTTP(res,
			httptest.NewRequestWithContext(principal.With(t.Context(), admin), http.MethodPost, "/", brokenBody{}))
		assert.Equal(t, http.StatusRequestTimeout, res.Code)
		assert.Zero(t, looks)

		a := &accessRig{left: time.Hour, handler: read}
		res, _ = a.ask(staff, brokenBody{})
		assert.Equal(t, http.StatusRequestTimeout, res.Code, "support")
	})
}
