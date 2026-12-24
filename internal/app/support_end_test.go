package app

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// TestSupportEndAnswered: a person who ends the own access from the session in the
// customer's organization gets the answer, in each protocol, also when the end has to
// wait so long that the gate looks at the access again.
func TestSupportEndAnswered(t *testing.T) {
	s := startSupportRPC(t)
	for _, contentType := range []string{"application/json", "application/proto", "application/grpc-web+proto"} {
		id := s.active(t)
		inside := clientIn(t, s.sys, s.customer.ID, s.sam)
		raw, err := proto.Marshal(&werbotv1.EndAccessRequest{Id: id.String()})
		require.NoError(t, err)
		switch contentType {
		case "application/json":
			raw = []byte(byID(id))
		case "application/grpc-web+proto":
			raw = append([]byte{0, 0, 0, 0, byte(len(raw))}, raw...) //nolint:gosec // under 100 bytes
		}
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = ANY($1) FOR UPDATE", []uuid.UUID{s.sam})
		require.NoError(t, err)
		released := make(chan error, 1)
		go func() { time.Sleep(400 * time.Millisecond); released <- tx.Rollback(t.Context()) }()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.base+endSupport, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Content-Type", contentType)
		start := time.Now()
		res, err := inside.Do(req)
		require.NoError(t, err, contentType)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, res.Body.Close())
		require.NoError(t, err, contentType)
		require.NoError(t, <-released)
		assert.Greater(t, time.Since(start), 300*time.Millisecond, "control: it waited")
		assert.Equal(t, http.StatusOK, res.StatusCode, "%s: %s", contentType, body)
		assert.Contains(t, string(body), id.String(), contentType)
		if contentType == "application/grpc-web+proto" {
			assert.Contains(t, string(body), "grpc-status: 0")
		}
		assert.Equal(t, "ended", s.status(t, id))
		code, _ := s.ask(t, inside, listSupport, "{}")
		assert.Equal(t, http.StatusUnauthorized, code, "the session is gone")
	}
}
