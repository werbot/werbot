package kubeproxy

import (
	"context"
	"encoding/binary"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// stream is a request whose answer comes part by part: a watch or a log.
type stream struct {
	mode    httpproxy.StreamMode // how its answer passes an output filter
	endless bool                 // the answer has no end of its own: a watch or a followed log
	file    bool                 // a file of a node: a log, or a listing or anything else
	events  eventCounter         // of a watch
}

type streamKey struct{}

// streamOf is the stream ctx carries; nil: the request is none.
func streamOf(ctx context.Context) *stream {
	st, _ := ctx.Value(streamKey{}).(*stream)
	return st
}

// newStream is the stream a request for t with query asks for; nil: none. The
// API server reads watch= only without the name of an object.
func newStream(method string, t target, query url.Values) *stream {
	if method != http.MethodGet {
		return nil
	}
	switch {
	case t.nodePath("logs"):
		return &stream{mode: httpproxy.StreamText, file: true}
	case t.resource == "pods" && t.sub == "log", t.nodePath("containerLogs"):
		return &stream{mode: httpproxy.StreamText, endless: truthy(query, "follow")}
	case t.sub != "proxy" && (t.watch || t.resource != "" && t.name == "" && truthy(query, "watch")):
		return &stream{mode: httpproxy.StreamLines, endless: true}
	}
	return nil
}

// nodePath reports a request for path of the kubelet of a node.
func (t target) nodePath(path string) bool {
	return t.resource == "nodes" && t.sub == "proxy" && t.behind == path
}

// truthy reads a flag of a query as the API server does.
func truthy(query url.Values, key string) bool {
	vs := query[key]
	return len(vs) > 0 && vs[0] != "0" && !strings.EqualFold(vs[0], "false")
}

// watchWriter counts the events of the answer to a watch.
type watchWriter struct {
	http.ResponseWriter
	events *eventCounter
}

func (w *watchWriter) WriteHeader(code int) {
	if code == http.StatusOK {
		w.events.start(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *watchWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.events.feed(p[:n])
	return n, err
}

func (w *watchWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// eventCounter counts the events in the body of a watch, whatever the sizes of
// the writes that feed it: a line of JSON each, or in protobuf a frame of 4 bytes
// of length and as many of payload. Of another type it counts none.
type eventCounter struct {
	n        int64
	json, pb bool
	hdr      [4]byte
	have     int    // bytes of hdr read
	skip     uint32 // payload bytes of the current frame still to pass
}

// start reads the form of the body from the headers of the answer.
func (c *eventCounter) start(h http.Header) {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	if h.Get("Content-Encoding") == "" {
		c.json, c.pb = mt == "application/json", mt == "application/vnd.kubernetes.protobuf"
	}
}

// feed advances over p, the next bytes of the body.
func (c *eventCounter) feed(p []byte) {
	switch {
	case c.json:
		for _, b := range p {
			if b == '\n' {
				c.n++
			}
		}
	case c.pb:
		c.frames(p)
	}
}

func (c *eventCounter) frames(p []byte) {
	for len(p) > 0 {
		if c.skip == 0 {
			k := copy(c.hdr[c.have:], p)
			c.have, p = c.have+k, p[k:]
			if c.have < len(c.hdr) {
				return
			}
			c.have, c.skip = 0, binary.BigEndian.Uint32(c.hdr[:])
		} else {
			k := min(uint64(len(p)), uint64(c.skip))
			c.skip, p = c.skip-uint32(k), p[k:] //nolint:gosec // k is at most skip
		}
		if c.skip == 0 {
			c.n++
		}
	}
}
