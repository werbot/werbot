package kubetest

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"

	"golang.org/x/net/websocket"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

// ForwardPath is the pattern of the port-forward of a pod, for Options.Routes.
const ForwardPath = "/api/v1/namespaces/{ns}/pods/{pod}/portforward"

const (
	forwardProtocol = "portforward.k8s.io"
	tunnelProtocol  = "SPDY/3.1+" + forwardProtocol // over a WebSocket, whose messages carry the SPDY
)

// Forward answers a port-forward over SPDY/3.1 and over a WebSocket: serve is the
// pod, called for each connection to one of its ports. Close of conn ends what the
// pod sends; an error is told to the client.
func Forward(serve func(port string, conn io.ReadWriteCloser) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f := &forwarder{serve: serve, waiting: map[string]httpstream.Stream{}}
		if r.Header.Get("Upgrade") != "websocket" {
			if _, err := httpstream.Handshake(r, w, []string{forwardProtocol}); err == nil {
				f.wait(spdy.NewResponseUpgrader().UpgradeResponse(w, r, f.accept))
			}
			return
		}
		websocket.Server{
			Handshake: func(c *websocket.Config, _ *http.Request) error {
				if !slices.Contains(c.Protocol, tunnelProtocol) {
					return errors.New("another protocol")
				}
				c.Protocol = []string{tunnelProtocol}
				return nil
			},
			Handler: func(ws *websocket.Conn) {
				ws.PayloadType = websocket.BinaryFrame
				if sc, err := spdy.NewServerConnection(ws, f.accept); err == nil {
					f.wait(sc)
				}
			},
		}.ServeHTTP(w, r)
	}
}

// forwarder is one upgraded connection: a pair of streams, for the data and for an
// error, is one connection to a port.
type forwarder struct {
	serve   func(port string, conn io.ReadWriteCloser) error
	mu      sync.Mutex
	waiting map[string]httpstream.Stream // the first of a pair, by request id
	streams []httpstream.Stream
}

func (f *forwarder) accept(s httpstream.Stream, replied <-chan struct{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams = append(f.streams, s)
	id := s.Headers().Get("requestID")
	other := f.waiting[id]
	if other == nil {
		f.waiting[id] = s
		return nil
	}
	delete(f.waiting, id)
	go func() {
		<-replied
		data, failed := other, s
		if s.Headers().Get("streamType") == "data" {
			data, failed = s, other
		}
		if err := f.serve(data.Headers().Get("port"), data); err != nil {
			_, _ = io.WriteString(failed, err.Error())
		}
		_ = failed.Close()
		_ = data.Close()
	}()
	return nil
}

// wait waits for the end of sc and frees whoever waits on one of its streams.
func (f *forwarder) wait(sc httpstream.Connection) {
	if sc == nil {
		return
	}
	<-sc.CloseChan()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.streams {
		_ = s.Reset()
	}
}
