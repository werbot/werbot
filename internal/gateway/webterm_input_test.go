package gateway

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Taken records a report of a web terminal; the first one comes before any output.
func (s *fakeStream) Taken(n int) error {
	s.lagged()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.taken) == 0 && s.out.Len() > 0 {
		return errors.New("the first report came after output")
	}
	s.taken = append(s.taken, n)
	return nil
}

// reports are the reports of s so far and their sum.
func (s *fakeStream) reports() (all []int, sum int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.taken {
		sum += n
	}
	return slices.Clone(s.taken), sum
}

// A web terminal says at once that it reports its input, then reports exactly
// what the session took: all of it, or nothing.
func TestWebTerminalReportsInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWebEnv(t, 10)
		reads, deaf := w.open(t, terminalTicket("echo")), w.open(t, terminalTicket("blocker"))
		synctest.Wait()
		for name, st := range map[string]*fakeStream{"echo": reads, "blocker": deaf} {
			all, _ := st.reports()
			assert.Equal(t, []int{0}, all, name)
		}

		want := 0
		for _, in := range []string{"ls\r", strings.Repeat("x", 32<<10), "é"} {
			reads.in <- frame{data: []byte(in)}
			want += len(in)
		}
		deaf.in <- frame{data: []byte("ls\r")}
		synctest.Wait()
		_, sum := reads.reports()
		assert.Equal(t, want, sum)
		all, _ := deaf.reports()
		assert.Equal(t, []int{0}, all, "the session reads nothing")
	})
}

// A report covers what was read, not what arrived. While the browser takes no
// output the reports wait, and the input goes on.
func TestWebTerminalReportsApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeStream{ctx: t.Context(), in: make(chan frame), closed: make(chan struct{})}
		term := newWebTerminal(st)
		go term.pump(func(error) {})
		go term.report()
		read := func(n int) {
			_, err := io.ReadFull(term, make([]byte, n))
			require.NoError(t, err)
			synctest.Wait()
		}
		st.in <- frame{data: []byte("0123456789")}
		read(10)
		go func() { st.in <- frame{data: []byte("0123456789")} }()
		synctest.Wait()
		_, sum := st.reports()
		assert.Equal(t, 10, sum, "the second part has arrived and nobody read it")

		st.slow.Store(int64(time.Minute))
		start := time.Now()
		read(10)
		for range 3 {
			st.in <- frame{data: []byte("0123456789")}
			read(10)
		}
		assert.Zero(t, time.Since(start), "no report holds up the input")
		_, sum = st.reports()
		assert.Equal(t, 10, sum)
		time.Sleep(3 * time.Minute)
		_, sum = st.reports()
		assert.Equal(t, 50, sum)

		go func() { st.in <- browserClosed }()
		_, err := term.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	})
}
