package gateway

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// firstData is the first data event of ch.
func firstData(t *testing.T, ch <-chan ObserveEvent) string {
	t.Helper()
	for {
		if ev := nextEvent(t, ch); len(ev.Data) > 0 {
			return string(ev.Data)
		}
	}
}

// cardTerminal reads the input of a terminal, records it, then prints a card.
var cardTerminal = funcConn{typ: "fake", kinds: []Kind{KindTerminal}, serve: func(_ context.Context, s *Session) error {
	in, _ := io.ReadAll(s.Terminal)
	s.Recording.Input(in)
	return card(s, s.Terminal)
}}

// terminalOf gives s a terminal that reads in and whose client side logs
// into log.
func terminalOf(s *Session, in string, log *eventLog) {
	s.Terminal = &Terminal{ReadWriter: readWriter{strings.NewReader(in), clientLog{name: "client", log: log}}, SetExitStatus: func(int) {}}
}

// gatedTerminal opens a gated terminal on fake with a moderator (bob) and
// an observer.
func gatedTerminal(t *testing.T, e *pipeEnv) (s *Session, obs, mod <-chan ObserveEvent) {
	t.Helper()
	s = e.open(t, "fake", KindTerminal)
	m, err := e.p.active.Moderate(s.ID, bob)
	require.NoError(t, err)
	t.Cleanup(m.Leave)
	return s, e.observe(t, s.ID), m.Events
}

// TestFilterTerminalMasksAllConsumers: the client, the recording, an
// observer and a moderator of a filtered terminal get its output only
// filtered; the input is recorded as it is.
func TestFilterTerminalMasksAllConsumers(t *testing.T) {
	for name, want := range map[string]string{"unfiltered": "card 4111\r\n", "filtered": "card ####\r\n"} { // the first: positive control
		t.Run(name, func(t *testing.T) {
			e, log, _ := digitEnv(t, name == "filtered")
			e.p.cfg.Runtime.AddGate((&testGate{on: "*", admit: startFollow}).gate())
			s, obs, mod := gatedTerminal(t, e)
			terminalOf(s, "ls 42\n", log)
			require.NoError(t, e.p.Run(t.Context(), s, cardTerminal))
			assert.Equal(t, []string{"in:ls 42\n", "out:" + want, "client:" + want, "close"}, log.all())
			assert.Equal(t, want, firstData(t, obs))
			assert.Equal(t, want, firstData(t, mod))
		})
	}
}

// TestFilterPausedTerminal: a pause still holds the client side of a
// filtered terminal; the moderators see its filtered output meanwhile.
func TestFilterPausedTerminal(t *testing.T) {
	e, log, _ := digitEnv(t, true)
	e.p.cfg.Runtime.AddGate((&testGate{on: "*", admit: startFollow}).gate())
	s, _, mod := gatedTerminal(t, e)
	terminalOf(s, "", log)
	s.gate.pause(0, true, "lunch")
	done := make(chan error, 1)
	printer := funcConn{typ: "fake", kinds: []Kind{KindTerminal}, serve: func(_ context.Context, s *Session) error { return card(s, s.Terminal) }}
	go func() { done <- e.p.Run(t.Context(), s, printer) }()
	assert.Equal(t, "card ####\r\n", firstData(t, mod))
	assert.NotContains(t, log.all(), "client:card ####\r\n", "held by the pause")
	s.gate.pause(0, false, "")
	require.NoError(t, <-done)
	assert.Contains(t, log.all(), "client:card ####\r\n")
}

// markerConsole is a console: it records a marker for the line it ran and
// writes and records its output.
type markerConsole struct{ funcConn }

func (markerConsole) ServeConsole(_ context.Context, s *Session) error {
	s.Recording.Marker("cat 4111")
	_, err := s.Terminal.Write([]byte("card 4111\r\n"))
	s.Recording.Output([]byte("card 4111\r\n"))
	return err
}

// TestFilterConsoleOutput: a console's output reaches the client, the
// recording and an observer filtered; its marker is recorded as it is.
func TestFilterConsoleOutput(t *testing.T) {
	e, log, _ := digitEnv(t, true)
	s := e.open(t, "fake", KindTerminal)
	obs := e.observe(t, s.ID)
	s.Console = true
	terminalOf(s, "", log)
	require.NoError(t, e.p.Run(t.Context(), s, markerConsole{}))
	assert.Equal(t, []string{"m:cat 4111", "out:card ####\r\n", "client:card ####\r\n", "close"}, log.all())
	assert.Equal(t, "card ####\r\n", firstData(t, obs))
}

// TestFilterExecStdoutStderr: an exec's stdout and stderr each pass their
// own filter stream; the credential is masked before the filter, so the
// filter, the client and the recording never get it.
func TestFilterExecStdoutStderr(t *testing.T) {
	e, log, filters := digitEnv(t, true)
	e.f.with(func(f *fakeControl) { f.policy.maskOutput = "all" })
	s, err := e.p.Open(t.Context(), e.cmdReq("fake", KindExec, "ls"))
	require.NoError(t, err)
	s.Secret = Secret{Kind: "password", Value: []byte("Secret-Value!")}
	s.Exec = &Exec{Command: "ls", Stdin: strings.NewReader(""), Stdout: clientLog{name: "stdout", log: log},
		Stderr: clientLog{name: "stderr", log: log}, SetExitStatus: func(int) {}}
	conn := funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(_ context.Context, s *Session) error {
		out, errOut := []byte("pw=Secret-Value! card 4111\n"), []byte("err 42\n")
		s.Recording.Output(out)
		_, _ = s.Exec.Stdout.Write(out)
		s.Recording.Output(errOut)
		_, err := s.Exec.Stderr.Write(errOut)
		return err
	}}
	require.NoError(t, e.p.Run(t.Context(), s, conn))
	assert.Equal(t, int64(2), (*filters)[0].streams.Load(), "one stream each")
	got := log.all()
	assert.Contains(t, got, "stdout:pw=[masked] card ####\n")
	assert.Contains(t, got, "stderr:err ##\n")
	assert.Contains(t, got, "out:pw=[masked] card ####\n")
	assert.Contains(t, got, "out:err ##\n")
	assert.NotContains(t, strings.Join(got, ""), "4111")
	assert.Equal(t, []string{"pw=[masked] card 4111\n", "err 42\n"}, (*filters)[0].in.all(), "the filter gets the output masked")
}

// TestFilterFlushOnEnd: the tail a filter holds reaches the recording and
// the client before the session end and the recording's close.
func TestFilterFlushOnEnd(t *testing.T) {
	e, log, _ := digitEnv(t, true)
	s := e.open(t, "fake", KindTerminal)
	terminalOf(s, "", log)
	conn := funcConn{typ: "fake", kinds: []Kind{KindTerminal}, serve: func(_ context.Context, s *Session) error {
		_, err := s.Terminal.Write([]byte("abc 1"))
		return err
	}}
	require.NoError(t, e.p.Run(t.Context(), s, conn))
	assert.Equal(t, []string{"out:abc #", "client:abc #", "close"}, log.all())
}

// TestFilterRestoresAfterServe: after Serve the close text reaches the
// client unfiltered and the session has its own terminal and recording
// again; an exec's result hashes its filtered output.
func TestFilterRestoresAfterServe(t *testing.T) {
	t.Run("terminal", func(t *testing.T) {
		spy := &filterSpy{}
		spy.tags()
		e := newFilterEnv(t, spy)
		log := &eventLog{}
		s := e.open(t, "fake", KindTerminal)
		terminalOf(s, "", log)
		s.Recording = logSink{ended: func() bool { return false }, log: log}
		idle := funcConn{typ: "fake", kinds: []Kind{KindTerminal}, serve: func(ctx context.Context, s *Session) error {
			e.p.active.cancel(s.ID, causeIdle)
			<-ctx.Done()
			return nil
		}}
		require.NoError(t, e.p.Run(t.Context(), s, idle))
		got := log.all()
		assert.Contains(t, got, "out:X", "the tail is recorded")
		assert.NotContains(t, got, "client:X", "no output of the target after the end")
		assert.Equal(t, "client:Session closed: idle timeout\r\n", got[len(got)-1], "the close text unfiltered")
		_, own := s.Recording.(logSink)
		assert.True(t, own)
		_, wrapped := s.Terminal.ReadWriter.(readWriter)
		assert.False(t, wrapped, "the client side is the front's again")
	})
	t.Run("exec", func(t *testing.T) {
		e, _, _ := digitEnv(t, true)
		s, err := e.p.Open(t.Context(), e.cmdReq("fake", KindExec, "ls"))
		require.NoError(t, err)
		s.Exec = &Exec{Command: "ls", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, SetExitStatus: func(int) {}}
		conn := funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(_ context.Context, s *Session) error {
			_, err := s.Exec.Stdout.Write([]byte("card 4111\n"))
			s.Exec.SetExitStatus(3)
			return err
		}}
		require.NoError(t, e.p.Run(t.Context(), s, conn))
		r := s.result()
		require.NotNil(t, r.ExitCode)
		sum := sha256.Sum256([]byte("card ####\n"))
		assert.Equal(t, []any{int32(3), sum[:]}, []any{*r.ExitCode, r.OutputSHA256}, "the outcome of the filtered output")
	})
}

// TestFilterWebTerminalFailure: a filter that fails mid-session ends a web
// terminal pii_filter_failed and closes its stream with error; the output it
// failed on never reaches the browser.
func TestFilterWebTerminalFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWebEnv(t, 10)
		spy := &filterSpy{}
		filters := spy.tags()
		w.p.cfg.Runtime = NewRuntime(w.reg, slog.New(slog.DiscardHandler))
		w.p.cfg.Runtime.AddOutputFilter(spy.filter())
		st := w.open(t, terminalTicket("echo"))
		synctest.Wait()
		id := w.session(t)
		require.Contains(t, st.output(), "win=120x40", "positive control: the filtered output reaches the browser")
		(*filters)[0].fail.Store(true)
		st.in <- frame{data: []byte(testPAN)}
		assert.Equal(t, "error", st.closedWith(t))
		assert.NotContains(t, st.output(), testPAN)
		assert.Contains(t, st.output(), "PII filter failed")
		assert.Equal(t, []string{"pii_filter_failed"}, w.endedWith(id))
	})
}

// TestFilterStreamWritersAndLateWrite: writers of one terminal at once
// reach the client whole; a write after Serve returned is refused and
// reaches no one.
func TestFilterStreamWritersAndLateWrite(t *testing.T) {
	e, log, _ := digitEnv(t, true)
	s := e.open(t, "fake", KindTerminal)
	terminalOf(s, "", log)
	var late io.Writer
	conn := funcConn{typ: "fake", kinds: []Kind{KindTerminal}, serve: func(_ context.Context, s *Session) error {
		late = s.Terminal
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				for range 50 {
					_, _ = s.Terminal.Write([]byte("n 7\n"))
				}
			})
		}
		wg.Wait()
		return nil
	}}
	require.NoError(t, e.p.Run(t.Context(), s, conn))
	n, err := late.Write([]byte("late 1\n"))
	assert.Equal(t, 0, n)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	got := strings.Join(log.all(), "")
	assert.Equal(t, 100, strings.Count(got, "client:n #\n"))
	assert.NotContains(t, got, "late")
}
