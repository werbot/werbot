package gateway

import (
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callFilter is a SessionFilter whose Cell and JSON run call and that keeps the
// number of calls without a lock, as a module may.
type callFilter struct {
	call  func() error
	calls int
}

func (*callFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

func (f *callFilter) Cell(_ string, v []byte) []byte {
	f.calls++
	if f.call() != nil {
		panic("filter panicked on " + testPAN)
	}
	return v
}

func (f *callFilter) JSON(v []byte) ([]byte, error) {
	f.calls++
	return v, f.call()
}

// filterCalls are the calls that share the lock of a Filter.
var filterCalls = map[string]func(f *Filter) error{
	"cell": func(f *Filter) error { _, err := f.Cell("c", []byte("v")); return err },
	"json": func(f *Filter) error { _, err := f.JSON([]byte("1")); return err },
}

// ends fails the test when do does not return: it waits for a lock.
func ends(t *testing.T, do func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); do() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock")
	}
}

// The values of a session come from several goroutines (parallel answers, the
// querylog); its modules get them one at a time.
func TestFilterOneCallAtATime(t *testing.T) {
	const each = 200
	var busy atomic.Bool
	var overlap atomic.Bool
	m := &callFilter{call: func() error {
		if !busy.CompareAndSwap(false, true) {
			overlap.Store(true)
		}
		runtime.Gosched() // lets another call in
		busy.Store(false)
		return nil
	}}
	f := NewFilter(m, m)
	var wg sync.WaitGroup
	for range 4 {
		for _, call := range filterCalls {
			wg.Go(func() {
				for range each {
					if err := call(f); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	wg.Wait()
	assert.False(t, overlap.Load(), "two calls at a time")
	assert.Equal(t, 2*4*len(filterCalls)*each, m.calls)
}

// A panic or an error of a module frees the lock before the failure is reported,
// once: what ends the session may use the filter again.
func TestFilterFailureFreesLock(t *testing.T) {
	for name, call := range filterCalls {
		f := NewFilter(&callFilter{call: func() error { return errors.New("cannot mask " + testPAN) }})
		reported := 0
		f.onFail = func() {
			reported++
			for _, again := range filterCalls {
				require.ErrorIs(t, again(f), ErrFilterFailed, name)
			}
		}
		ends(t, func() { assert.Equal(t, ErrFilterFailed, call(f), name) })
		ends(t, func() { assert.Equal(t, ErrFilterFailed, call(f), name) })
		assert.Equal(t, 1, reported, name)
	}
}

// Fail from inside a module call returns: it does not wait for the lock.
func TestFilterFailInsideCall(t *testing.T) {
	for name, call := range filterCalls {
		var f *Filter
		m := &callFilter{call: func() error { return f.Fail() }}
		f = NewFilter(m)
		n := failures(f)
		ends(t, func() { require.ErrorIs(t, call(f), ErrFilterFailed, name) })
		assert.Equal(t, [2]int{1, 1}, [2]int{*n, m.calls}, name)
	}
}

// A call that waited while another one failed does not reach the module.
func TestFilterNoCallAfterFailure(t *testing.T) {
	for name, call := range filterCalls {
		for range 200 {
			entered, release := make(chan struct{}), make(chan struct{})
			m := &callFilter{}
			m.call = func() error {
				if m.calls == 1 {
					close(entered)
					<-release
				}
				return errors.New("cannot mask")
			}
			f := NewFilter(m)
			n := failures(f)
			var wg sync.WaitGroup
			wg.Go(func() { _ = call(f) })
			<-entered
			for range 4 {
				wg.Go(func() { _ = call(f) })
			}
			runtime.Gosched()
			close(release)
			wg.Wait()
			require.Equal(t, [2]int{1, 1}, [2]int{*n, m.calls}, name)
		}
	}
}
