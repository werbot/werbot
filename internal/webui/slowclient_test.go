package webui_test

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/webui"
)

// TestSlowClientReadsAnswer: a client whose body does not come reads the answer of the API
// server through werbot web, which does not wait for the body any longer.
func TestSlowClientReadsAnswer(t *testing.T) {
	never := func(*http.Request) bool { return false }
	limits := httpserver.Limits{Body: 300 * time.Millisecond, Answer: time.Minute, Steady: never}
	api := httptest.NewServer(httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "the body is late", http.StatusBadRequest)
		}
	}), limits))
	t.Cleanup(api.Close)
	limits.Body *= 2
	webui.SetClientLimits(t, limits)
	web := newWeb(t, webui.Config{APIURL: api.URL}, nil, nil)
	conn, err := net.Dial("tcp", web.Listener.Addr().String()) //nolint:noctx // the test closes it
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = fmt.Fprint(conn, "POST /api/x HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n12")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	b, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(b), "HTTP/1.1 408 "), "%s", b)
	assert.Contains(t, string(b), "the body is late")
}
