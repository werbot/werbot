package kubeproxy_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// testPAN is a published card-network test number, escaped its form with an escape
// of JSON.
const testPAN, escapedPAN = "4111111111111111", `\u0034\u003111111111111111`

// panFilter masks testPAN as "[pan]". It decodes JSON documents, holds the last line
// of a stream until it ends, fails on "boom" and counts its calls.
type panFilter struct{ json, cell, stream atomic.Int64 }

func maskPAN(v []byte) []byte { return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]")) }

func (f *panFilter) Cell(_ string, v []byte) []byte {
	f.cell.Add(1)
	return maskPAN(v)
}

func (f *panFilter) JSON(v []byte) ([]byte, error) {
	if !bytes.Contains(v, []byte(`"decision":`)) { // a line of the querylog passes at any time
		f.json.Add(1)
	}
	var doc any
	if err := json.Unmarshal(v, &doc); err != nil {
		return nil, err
	}
	if bytes.Contains(v, []byte("boom")) {
		return nil, errors.New("cannot mask " + testPAN)
	}
	b, err := json.Marshal(doc)
	return maskPAN(b), err
}

func (f *panFilter) Stream(dst io.Writer) io.WriteCloser {
	f.stream.Add(1)
	return &panStream{dst: dst}
}

type panStream struct {
	dst  io.Writer
	held []byte
}

func (s *panStream) Write(p []byte) (int, error) {
	s.held = append(s.held, p...)
	if bytes.Contains(s.held, []byte("boom")) {
		return 0, errors.New("cannot mask " + testPAN)
	}
	n := bytes.LastIndexByte(s.held, '\n') + 1
	_, err := s.dst.Write(maskPAN(s.held[:n]))
	s.held = s.held[n:]
	return len(p), err
}

func (s *panStream) Close() error {
	_, err := s.dst.Write(maskPAN(s.held))
	return err
}

// newFiltered is newEnv of a session whose output f filters; nil: none does.
func newFiltered(t testing.TB, f *panFilter, routes map[string]http.HandlerFunc) *env {
	t.Helper()
	e := newEnv(t, kubetest.Options{Routes: routes})
	e.session.Resource = resource(t, e.cfg)
	if f != nil {
		e.hooks.Filter = gateway.NewFilter(f)
	}
	return e
}

// saying answers with body.
func saying(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// parting answers with each of parts as it comes, until parts is closed or the
// request ends.
func parting(contentType string, parts <-chan string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		for {
			_ = http.NewResponseController(w).Flush()
			select {
			case p, ok := <-parts:
				if !ok {
					return
				}
				_, _ = io.WriteString(w, p)
			case <-r.Context().Done():
				return
			}
		}
	}
}
