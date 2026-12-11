package gateway

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errClientGone }

var errClientGone = errors.New("client gone")

// failures binds f to a failure count and returns it.
func failures(f *Filter) *int {
	n := new(int)
	f.onFail = func() { *n++ }
	return n
}

// TestFilterChain: without session filters there is no Filter; with them
// every value passes them in order, a stream through each one's Stream,
// and Close flushes them from the first to the last.
func TestFilterChain(t *testing.T) {
	assert.Nil(t, NewFilter())
	var none *Filter
	assert.Equal(t, Restrictions{}, none.restrictions(), "no rule: no restriction")

	a, b := &tagFilter{tag: "a"}, &tagFilter{tag: "b"}
	f := NewFilter(a, b)
	assert.Equal(t, RestrictAll, f.restrictions())
	n := failures(f)

	got, err := f.Cell("c", []byte("v"))
	require.NoError(t, err)
	assert.Equal(t, "vab", string(got), "a, then b")
	got, err = f.JSON([]byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, "{}ab", string(got))

	var out bytes.Buffer
	w := f.Stream(&out)
	_, err = w.Write([]byte("v"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	assert.Equal(t, "vab"+"Ab"+"B", out.String(), "a's tail passes b, then b's tail")
	assert.Zero(t, *n)
}

// TestFilterFailsClosed: a panic or an error of a session filter is the
// filter's failure, reported once; from then on no value passes and no
// module method runs. An error of the client is no failure.
func TestFilterFailsClosed(t *testing.T) {
	a := &tagFilter{tag: "a"}
	f := NewFilter(a)
	n := failures(f)

	w := f.Stream(failWriter{})
	_, err := w.Write([]byte("v"))
	require.ErrorIs(t, err, errClientGone, "the client's error")
	assert.Zero(t, *n, "no failure")
	var out bytes.Buffer
	open := f.Stream(&out) // a stream opened before the failure

	a.fail.Store(true)
	_, err = f.JSON([]byte("{}"))
	require.ErrorIs(t, err, ErrFilterFailed)
	assert.NotContains(t, err.Error(), testPAN, "the module's text stays out")
	assert.Equal(t, 1, *n)

	calls := a.calls.Load()
	for _, w := range []io.WriteCloser{open, f.Stream(&out)} {
		_, err = w.Write([]byte("v"))
		require.ErrorIs(t, err, ErrFilterFailed)
		require.ErrorIs(t, w.Close(), ErrFilterFailed)
	}
	_, err = f.Cell("c", []byte("v"))
	require.ErrorIs(t, err, ErrFilterFailed)
	assert.Empty(t, out.String(), "nothing written after the failure")
	assert.Equal(t, calls, a.calls.Load(), "the module is not called again")
	assert.Equal(t, 1, *n, "reported once")

	for name, use := range map[string]func(f *Filter) error{
		"cell":   func(f *Filter) error { _, err := f.Cell("c", []byte("v")); return err },
		"json":   func(f *Filter) error { _, err := f.JSON([]byte("v")); return err },
		"fail":   func(f *Filter) error { return f.Fail() },
		"stream": func(f *Filter) error { _, err := f.Stream(&out).Write([]byte("v")); return err },
		"stream error": func(f *Filter) error {
			f.fs[0].(*tagFilter).fail.Store(true)
			_, err := f.Stream(&out).Write([]byte("v"))
			return err
		},
		"close": func(f *Filter) error {
			w := f.Stream(&out)
			p := f.fs[0].(*tagFilter)
			p.panics.Store(true)
			return w.Close()
		},
		"open": func(f *Filter) error { f.fs[0].(*tagFilter).panics.Store(true); return f.Stream(&out).Close() },
	} {
		p := &tagFilter{tag: "p"}
		f := NewFilter(p)
		n := failures(f)
		if name != "close" && name != "open" && name != "stream error" {
			p.panics.Store(true)
		}
		out.Reset()
		require.ErrorIs(t, use(f), ErrFilterFailed, name)
		assert.Equal(t, 1, *n, name)
		assert.Empty(t, out.String(), name)
	}
}

// TestFilterStreamNoWriteAfterFailure: a module writer that writes after
// its filter failed (a tail held on a timer, say) reaches neither the
// client nor the recording, also at Close.
func TestFilterStreamNoWriteAfterFailure(t *testing.T) {
	f := NewFilter(&tagFilter{tag: "x"})
	var dst bytes.Buffer
	st := f.Stream(&dst)
	module := st.(*filterStream).ws[0].(*tagStream) // keeps the stream's destination
	_, err := module.dst.Write([]byte("before"))
	require.NoError(t, err, "positive control: a write before the failure passes")
	require.ErrorIs(t, f.Fail(), ErrFilterFailed)
	_, err = module.dst.Write([]byte(testPAN))
	require.ErrorIs(t, err, ErrFilterFailed)
	require.ErrorIs(t, st.Close(), ErrFilterFailed)
	_ = module.Close() // the module flushes its tail itself
	assert.Equal(t, "before", dst.String())
}
