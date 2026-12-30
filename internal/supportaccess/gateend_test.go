package supportaccess

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSupportEndIsAnswered: of all methods that are not closed only EndAccess answers
// after the end of the access, and only when its body came before the end.
func TestSupportEndIsAnswered(t *testing.T) {
	const end = werbotv1connect.SupportAccessServiceEndAccessProcedure
	staff, _ := people()
	ask := func(procedure string, bodyLate, answerLate bool) (status int, body string, ran bool) {
		synctest.Test(t, func(_ *testing.T) {
			left := time.Hour
			over := func(now bool) {
				if time.Sleep(accessCheck); now {
					left = 0
				}
			}
			mux := http.NewServeMux()
			mux.HandleFunc(procedure, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.ReadAll(r.Body); err != nil {
					http.Error(w, "customer data", http.StatusBadRequest)
					return
				}
				ran = true
				over(answerLate)
				_, _ = io.WriteString(w, "answer")
			})
			res := httptest.NewRecorder()
			Gate(mux, nil, nil, func(context.Context, principal.Principal) (time.Duration, error) { return left, nil }, nil, slog.New(slog.DiscardHandler)).
				ServeHTTP(res, httptest.NewRequestWithContext(principal.With(context.Background(), staff), http.MethodPost, procedure,
					lateBody{strings.NewReader("body"), func() { over(bodyLate) }}))
			status, body = res.Code, res.Body.String()
		})
		return status, body, ran
	}
	for procedure, d := range procedures {
		if d != opened && d != own {
			continue
		}
		_, body, _ := ask(procedure, false, false)
		assert.Equal(t, "answer", body, "control: %s", procedure)
		status, body, _ := ask(procedure, false, true)
		assert.Equal(t, procedure == end, status == http.StatusOK && body == "answer", "%s: %d %s", procedure, status, body)
	}
	status, body, ran := ask(end, true, false)
	assert.Equal(t, http.StatusUnauthorized, status, body)
	assert.False(t, ran, "a body that comes after the end")
}
