package kubeproxy_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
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
