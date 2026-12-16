package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

func init() {
	// filterq is a database type whose streams record queries; its gateway
	// connector (filterConn) filters its output and is served only while a
	// test needs it (withFilterConn)
	connector.Register(connector.Type{Name: "filterq", Category: connector.CategoryDatabases, NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"filterq.connect"}, Kinds: []connector.Kind{connector.KindStream},
		Recorded: []connector.Kind{connector.KindStream}, RecordFormat: connector.RecordQuerylog,
		Endpoint: func(proto.Message) connector.Endpoint { return connector.Endpoint{AnyTarget: true, NoHealth: true} }})
}

// testPAN is a published card-network test number.
const testPAN = "4111111111111111"

// filterConn is "filterq": it answers each line of its stream with the
// line passed through the session's filter (Cell "line"), or as it is
// without one; a filter error ends it with nothing written.
type filterConn struct{}

func (filterConn) Type() string   { return "filterq" }
func (filterConn) Kinds() []Kind  { return []Kind{KindStream} }
func (filterConn) FiltersOutput() {}
func (filterConn) Serve(ctx context.Context, s *Session) error {
	f := HooksFrom(ctx).Filter
	sc := bufio.NewScanner(s.Stream)
	for sc.Scan() {
		out := sc.Bytes()
		if f != nil {
			var err error
			if out, err = f.Cell("line", out); err != nil {
				return err
			}
		}
		if _, err := s.Stream.Write(append(slices.Clone(out), '\n')); err != nil {
			return err
		}
	}
	return sc.Err()
}

// withFilterConn serves filterq with filterConn until the test ends.
func withFilterConn(t *testing.T) {
	t.Helper()
	RegisterConnector(filterConn{})
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		delete(connRegs, "filterq")
	})
}

// tagFilter is a SessionFilter that appends tag to every cell, JSON
// document and stream write; a stream's Close writes tag in upper case.
// While panics is set every method panics; while fail is set JSON and
// stream writes fail with an error that carries testPAN. calls counts the calls.
type tagFilter struct {
	tag          string
	panics, fail atomic.Bool
	calls        atomic.Int64
}

func (f *tagFilter) hit() {
	f.calls.Add(1)
	if f.panics.Load() {
		panic("filter panicked on " + testPAN)
	}
}

func (f *tagFilter) Cell(_ string, v []byte) []byte {
	f.hit()
	return append(slices.Clip(v), f.tag...)
}

func (f *tagFilter) JSON(v []byte) ([]byte, error) {
	f.hit()
	if f.fail.Load() {
		return nil, errors.New("json: cannot mask " + testPAN)
	}
	return append(slices.Clip(v), f.tag...), nil
}

func (f *tagFilter) Stream(dst io.Writer) io.WriteCloser {
	f.hit()
	return &tagStream{f: f, dst: dst}
}

type tagStream struct {
	f   *tagFilter
	dst io.Writer
}

func (s *tagStream) Write(p []byte) (int, error) {
	s.f.hit()
	if s.f.fail.Load() {
		return 0, errors.New("stream: cannot mask " + testPAN)
	}
	if _, err := s.dst.Write(append(slices.Clone(p), s.f.tag...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *tagStream) Close() error {
	s.f.hit()
	_, err := io.WriteString(s.dst, strings.ToUpper(s.f.tag))
	return err
}

// filterSpy is an output filter whose Session answers with answer (nil:
// no rule applies); it keeps the sessions it was asked for, the deadline
// of each ctx and the error each ctx ended with.
type filterSpy struct {
	answer func(ctx context.Context) (sdk.SessionFilter, error)

	mu    sync.Mutex
	seen  []sdkgw.Session
	ctxs  []context.Context
	asked atomic.Int64
}

func (s *filterSpy) filter() OutputFilter {
	return OutputFilter{Feature: "pii_masking", Session: func(ctx context.Context, ss sdkgw.Session) (sdk.SessionFilter, error) {
		s.asked.Add(1)
		s.mu.Lock()
		s.seen, s.ctxs = append(s.seen, ss), append(s.ctxs, ctx)
		answer := s.answer
		s.mu.Unlock()
		if answer == nil {
			return nil, nil
		}
		return answer(ctx)
	}}
}

// set makes the spy answer with fn from now on.
func (s *filterSpy) set(fn func(ctx context.Context) (sdk.SessionFilter, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = fn
}

// tags makes the spy answer with a new tagFilter "x" per session and
// returns where it keeps them.
func (s *filterSpy) tags() *[]*tagFilter {
	var mu sync.Mutex
	all := &[]*tagFilter{}
	s.set(func(context.Context) (sdk.SessionFilter, error) {
		mu.Lock()
		defer mu.Unlock()
		f := &tagFilter{tag: "x"}
		*all = append(*all, f)
		return f, nil
	})
	return all
}

// newFilterEnv is a pipeEnv whose Runtime holds spy, with the resources
// fake (fake), querylog (querylogger, no FiltersOutput), fq (filterq,
// FiltersOutput, served by filterConn), streamonly (records a stream as a
// terminal) and denied (forbidden).
func newFilterEnv(t *testing.T, spy *filterSpy) *pipeEnv {
	t.Helper()
	withFilterConn(t)
	e := newPipeEnv(t, 10)
	e.m["rq"], e.m["rfq"] = uuid.New(), uuid.New()
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rfake", "fake", "fake"}, res{"rq", "querylog", "querylogger"},
		res{"rfq", "fq", "filterq"}, res{"rstream", "streamonly", "streamonly"}, res{"rdenied", "denied", "fake"}))
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.AddOutputFilter(spy.filter())
	return e
}

// streamReq is a stream request to resource with a target.
func (e *pipeEnv) streamReq(resource string) OpenRequest {
	r := e.req(resource, KindStream)
	r.Target = "10.0.0.1:5432"
	return r
}
