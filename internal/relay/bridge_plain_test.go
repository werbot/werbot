package relay

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBridgeFramesArePlain: two replicas agree on no compression for a bridged
// stream of either kind, in both directions, and its data arrives.
func TestBridgeFramesArePlain(t *testing.T) {
	const accept, encoding = "Connect-Accept-Encoding", "Connect-Content-Encoding"
	for kind, open := range map[string]func(*Relay) (Pipe, error){
		slotWeb: func(r *Relay) (Pipe, error) { return r.Terminal(context.Background(), nobody, "web1", 80, 24) },
		slotSSH: func(r *Relay) (Pipe, error) { return r.Open(context.Background(), nobody, uuid.New()) },
	} {
		t.Run(kind, func(t *testing.T) {
			type headers struct{ req, res http.Header }
			served := make(chan headers, 1)
			c := newCluster(t, 2, func(_ int, r *Relay) {
				inner := r.mux
				r.mux = http.NewServeMux()
				r.mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
					inner.ServeHTTP(w, req)
					served <- headers{req.Header, w.Header()}
				})
			})
			g := startGateway(t, c, c.rs[1])
			p, err := open(c.rs[0])
			require.NoError(t, err)
			gw := peer(t, g)
			require.NoError(t, p.Write([]byte("to the gateway")))
			assert.Equal(t, "to the gateway", readData(t, gw))
			require.NoError(t, gw.Write([]byte("to the client")))
			assert.Equal(t, "to the client", readData(t, p))
			require.NoError(t, p.Close(ReasonClosed))
			require.NoError(t, take(t, g.results))

			h := take(t, served)
			assert.Equal(t, "application/connect+proto", h.res.Get("Content-Type"), "the headers of the bridged stream")
			assert.Empty(t, h.req.Values(accept), "the bridge asks for no compression")
			assert.Empty(t, h.req.Values(encoding), "frames from the gateway")
			assert.Empty(t, h.res.Values(encoding), "frames to the gateway")
		})
	}
}
