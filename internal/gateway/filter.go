package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/werbot/werbot/sdk"
)

// FiltersOutput marks a connector whose streams pass their output through
// SessionHooks.Filter; under an output filter the streams of any other
// connector are refused (ErrFilterUnsupported).
type FiltersOutput interface{ FiltersOutput() }

var (
	// ErrFilterFailed is an output filter that failed: before the start the
	// session is refused, after it the session ends EndReasonFilterFailed.
	ErrFilterFailed = errors.New("pii filter failed")
	// ErrFilterUnsupported refuses a session an output filter applies to
	// whose output its connector cannot pass through the filter.
	ErrFilterUnsupported = fmt.Errorf("%w: pii masking is not supported for this session", ErrDenied)
)

// EndReasonFilterFailed ends a session whose output filter failed.
const EndReasonFilterFailed = "pii_filter_failed"

// filterReason is the denial reason of a refusal of the output filters; ""
// for any other error.
func filterReason(err error) string {
	switch {
	case errors.Is(err, ErrFilterUnsupported):
		return "pii_unsupported"
	case errors.Is(err, ErrFilterFailed):
		return EndReasonFilterFailed
	}
	return ""
}

// Filter is the chain of the session filters of one session, in the order
// the modules added their output filters. A panic or an error of any of
// them is its failure: reported once (onFail), after which no value passes
// and no module method runs. Cell and JSON are called from several goroutines (a
// reply, a querylog line), but the modules get one call at a time.
type Filter struct {
	fs       []sdk.SessionFilter
	mu       sync.Mutex // held during the module calls of Cell and JSON and free again before their failure is reported
	failed   atomic.Bool
	reported atomic.Bool
	onFail   func() // set by Run before the session is served; nil: none
}

// NewFilter returns the chain of fs; nil without any.
func NewFilter(fs ...sdk.SessionFilter) *Filter {
	if len(fs) == 0 {
		return nil
	}
	return &Filter{fs: fs}
}

// restrictions are those of a session filtered by f: RestrictAll, none
// without a filter.
func (f *Filter) restrictions() Restrictions {
	if f == nil {
		return Restrictions{}
	}
	return RestrictAll
}

// Fail marks f failed and returns ErrFilterFailed: a connector calls it for
// a message it cannot pass through f (over dbproxy.MaxFilterBuffer, or one
// it cannot decode under the filter). Only the first failure is reported:
// it ends the session pii_filter_failed.
func (f *Filter) Fail() error {
	f.failed.Store(true)
	if f.reported.CompareAndSwap(false, true) && f.onFail != nil {
		f.onFail()
	}
	return ErrFilterFailed
}

// guard turns a panic of a module method into the failure of f.
func (f *Filter) guard(err *error) {
	if recover() != nil {
		*err = f.Fail()
	}
}

// unlock ends the module calls of Cell or JSON. With an error, or a panic, which
// leaves the error set before them, f failed: the next call sees it.
func (f *Filter) unlock(err *error) {
	if *err != nil {
		f.failed.Store(true)
	}
	f.mu.Unlock()
}

// settle reports the failure of Cell or JSON once the lock is free.
func (f *Filter) settle(err *error) {
	if recover() != nil || *err != nil {
		*err = f.Fail()
	}
}

// Cell passes the value v of column through the chain.
func (f *Filter) Cell(column string, v []byte) (out []byte, err error) {
	defer f.settle(&err)
	f.mu.Lock()
	defer f.unlock(&err)
	err = ErrFilterFailed // until the modules returned
	if f.failed.Load() {
		return nil, err
	}
	for _, sf := range f.fs {
		v = sf.Cell(column, v)
	}
	return v, nil
}

// JSON passes the JSON document v through the chain.
func (f *Filter) JSON(v []byte) (out []byte, err error) {
	defer f.settle(&err)
	f.mu.Lock()
	defer f.unlock(&err)
	err = ErrFilterFailed // until the modules returned
	if f.failed.Load() {
		return nil, err
	}
	for _, sf := range f.fs {
		var failure error
		if v, failure = sf.JSON(v); failure != nil {
			return nil, err
		}
	}
	return v, nil
}

// Stream returns a writer that passes an output stream through the chain to
// dst; its Close writes the tails the filters hold, the first filter's
// first. An error of dst is passed on and is no failure.
func (f *Filter) Stream(dst io.Writer) io.WriteCloser {
	fs := &filterStream{f: f, dst: &dstWriter{w: dst, f: f}}
	_ = fs.open() // a failure leaves it failed: it writes nothing
	return fs
}

// filterStream is a stream through a Filter: ws[0] is the first filter's
// writer, each writing into the next, the last into dst.
type filterStream struct {
	f   *Filter
	dst *dstWriter
	ws  []io.WriteCloser
}

// dstWriter keeps the error of the stream's own destination; once f failed
// it writes nothing (a module writer may still write a held tail).
type dstWriter struct {
	w   io.Writer
	f   *Filter
	err error
}

func (d *dstWriter) Write(p []byte) (int, error) {
	if d.f.failed.Load() {
		return 0, ErrFilterFailed
	}
	n, err := d.w.Write(p)
	if err != nil {
		d.err = err
	}
	return n, err
}

// open builds the writers from the last filter to the first.
func (s *filterStream) open() (err error) {
	if s.f.failed.Load() {
		return ErrFilterFailed
	}
	defer s.f.guard(&err)
	s.ws = make([]io.WriteCloser, len(s.f.fs))
	var next io.Writer = s.dst
	for i := len(s.f.fs) - 1; i >= 0; i-- {
		s.ws[i] = s.f.fs[i].Stream(next)
		next = s.ws[i]
	}
	return nil
}

func (s *filterStream) Write(p []byte) (n int, err error) {
	if s.f.failed.Load() {
		return 0, ErrFilterFailed
	}
	defer s.f.guard(&err)
	n, err = s.ws[0].Write(p)
	return n, s.check(err)
}

// Close closes the writers from the first filter's to the last's, each
// flushing its tail into the next.
func (s *filterStream) Close() (err error) {
	if s.f.failed.Load() {
		return ErrFilterFailed
	}
	defer s.f.guard(&err)
	for _, w := range s.ws {
		if err := s.check(w.Close()); err != nil {
			return err
		}
	}
	return nil
}

// check passes an error of dst on and makes any other error a failure.
func (s *filterStream) check(err error) error {
	switch {
	case err == nil:
		return nil
	case s.dst.err != nil:
		return s.dst.err
	}
	return s.f.Fail()
}

// bindFilter binds the filter of s to the session: its first failure
// counts werbot_gateway_filter_failures_total, is logged without content
// and ends s pii_filter_failed through cancel.
func (p *Pipeline) bindFilter(s *Session, cancel context.CancelCauseFunc) {
	if s.filter == nil {
		return
	}
	failures := p.cfg.Metrics.Counter("werbot_gateway_filter_failures_total", "Sessions ended because their output filter failed.")
	s.filter.onFail = func() {
		failures.Inc()
		p.log.Warn("session: output filter failed", "session_id", s.ID)
		cancel(endCause(EndReasonFilterFailed))
	}
}
