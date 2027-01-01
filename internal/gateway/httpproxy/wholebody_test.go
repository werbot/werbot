package httpproxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closedBody is a request body that the server has closed when all of it is read,
// as it does when the application answers fast.
type closedBody struct{ io.Reader }

func (closedBody) Close() error { return nil }

func (b closedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = http.ErrBodyReadAfterClose
	}
	return n, err
}

// A request whose body the server has closed after its last byte keeps its answer.
func TestAnswerAfterBodyClosed(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done(): // the proxy dropped the connection
		case <-time.After(200 * time.Millisecond):
		}
		_, _ = io.WriteString(w, "done")
	})
	r := post("/a", "application/json", "")
	r.Body, r.ContentLength = closedBody{strings.NewReader("{}")}, 2
	w := do(proxyTo(t, u, Config{}), r)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "done", w.Body.String())
}
