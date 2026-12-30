package session_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// TestReplayPlaceWithoutReader: clients that do not read their replay give its place back
// after the limit of the server, so four of them do not keep the others of their organization
// out. A replay that is read arrives as a whole.
func TestReplayPlaceWithoutReader(t *testing.T) {
	const size = 1 << 20 // of a chunk; the whole is more than the buffers of two sockets
	e := newRecEnv(t)
	var gz, hashes [][]byte
	prev := hashchain.Genesis()
	for range 16 {
		gz = append(gz, gzipOf(t, bytes.Repeat([]byte("x"), size)))
		prev = hashchain.Next(prev, gz[len(gz)-1])
		hashes = append(hashes, prev)
	}
	e.ingestAll(t, gz, hashes)
	require.NoError(t, e.finish(t, len(gz), sumLen(gz), prev))

	owner := e.as(e.f.OwnerID)
	mux := http.NewServeMux()
	mux.Handle("GET /api/recordings/{file}", session.NewReplayHandler(session.New(e.pool), e.rec, slog.New(slog.DiscardHandler)))
	srv := httptest.NewServer(httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), *owner)))
	}), httpserver.Limits{Answer: 8 * time.Second})) // longer than a replay waits for its place
	defer srv.Close()
	for range 4 {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String()) //nolint:noctx // the test closes it
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", castPath(e.sid))
		require.NoError(t, err)
		status, err := bufio.NewReader(conn).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "HTTP/1.1 200 OK\r\n", status)
	}
	get := func() (int, int64) {
		res, err := srv.Client().Get(srv.URL + castPath(e.sid)) //nolint:noctx // a client of the test
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		n, err := io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		return res.StatusCode, n
	}
	code, _ := get()
	require.Equal(t, http.StatusServiceUnavailable, code, "control: every place of the organization is taken")
	require.Eventually(t, func() bool {
		code, n := get()
		return code == http.StatusOK && assert.Equal(t, int64(16*size), n)
	}, 10*time.Second, 100*time.Millisecond)
}
