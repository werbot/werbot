package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// step is one thing a scripted gate does; an error ends its Admit with it.
type step func(ctl sdkgw.GateControl) error

// scripted is an Admit that runs the steps of ch in order, until ch closes
// or the session ends.
func scripted(ch <-chan step) func(context.Context, sdkgw.GateControl) error {
	return func(ctx context.Context, ctl sdkgw.GateControl) error {
		for {
			select {
			case f, ok := <-ch:
				if !ok {
					return nil
				}
				if err := f(ctl); err != nil {
					return err
				}
			case <-ctx.Done():
				return nil
			}
		}
	}
}

func doStart(ctl sdkgw.GateControl) error  { ctl.Start(); return nil }
func doWait(msg string) step               { return func(ctl sdkgw.GateControl) error { ctl.Wait(msg); return nil } }
func doPause(r string) step                { return func(ctl sdkgw.GateControl) error { ctl.Pause(r); return nil } }
func doResume(ctl sdkgw.GateControl) error { ctl.Resume(); return nil }
func doTerminate(r string) step {
	return func(ctl sdkgw.GateControl) error { ctl.Terminate(r); return nil }
}
func doFail(err error) step           { return func(sdkgw.GateControl) error { return err } }
func doPanic(sdkgw.GateControl) error { panic("gate bug") }
func steps(first ...step) chan step {
	ch := make(chan step, 16)
	for _, f := range first {
		ch <- f
	}
	return ch
}

const waitLine = "Waiting for moderator… https://werbot.test/ee/moderation/1"

// runGated opens a terminal on resource of e and runs it on a pipe with the
// connector of the same name; it returns the user's side and the end of Run.
func runGated(t *testing.T, e *pipeEnv, resource string) (*Session, net.Conn, <-chan struct{}) {
	t.Helper()
	s := e.open(t, resource, KindTerminal)
	client, server := net.Pipe()
	s.Terminal = &Terminal{ReadWriter: server, Window: Window{Cols: 80, Rows: 24}}
	c, _ := LookupConnector(resource)
	done := make(chan struct{})
	go func() { defer close(done); _ = e.p.Run(t.Context(), s, c) }()
	t.Cleanup(func() { _ = client.Close(); <-done })
	return s, client, done
}

// silent reports that client gets nothing within d of bubble time.
func silent(t *testing.T, client net.Conn, d time.Duration) {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(d)))
	n, err := client.Read(make([]byte, 64))
	var ne net.Error
	require.True(t, errors.As(err, &ne) && ne.Timeout(), "got %d bytes, %v", n, err)
}

func TestGateWaitTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doWait(waitLine))
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		_, client, _ := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")
		silent(t, client, time.Second) // the connector does not run
		ch <- doStart
		readText(t, client, "win=80x24\n")
	})
}

func TestNoBytesBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doWait(waitLine))
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		_, client, _ := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")
		go func() { _, _ = client.Write([]byte("rm -rf /\r")) }()
		silent(t, client, time.Second) // no echo: nothing read the input
		ch <- doStart
		readText(t, client, "win=80x24\n")
		readText(t, client, "rm -rf /\r") // held, not lost
	})
}

func TestGateWaitHoldsIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doWait(waitLine))
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		e.p.cfg.IdleTimeout, e.p.cfg.MaxDuration = time.Minute, time.Hour
		ungated := e.open(t, "blocker", KindTerminal)
		cut := e.runBlocker(t, ungated)
		s, client, done := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")

		e.p.active.expire(time.Now().Add(2 * time.Minute))
		<-cut // positive control: the idle limit cuts an ungated session
		synctest.Wait()
		require.NotContains(t, e.f.endsOf(s.ID), "idle_timeout", "waiting holds the idle limit")
		ch <- doStart
		readText(t, client, "win=80x24\n")
		ch <- doPause("r")
		readText(t, client, "\r\nSession paused: r\r\n")
		e.p.active.expire(time.Now().Add(2 * time.Minute))
		synctest.Wait()
		require.Empty(t, e.f.endsOf(s.ID), "a pause holds the idle limit")

		e.p.active.expire(time.Now().Add(2 * time.Hour))
		readText(t, client, "Session closed: max duration reached\r\n") // past the pause
		<-done
		assert.Equal(t, []string{"max_duration"}, e.endedWith(s.ID), "the max duration still counts")
	})
}

func TestGateAfterStartFailsClosed(t *testing.T) {
	for name, fail := range map[string]step{"error": doFail(errors.New("server gone")), "panic": doPanic} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch := steps(doStart)
				e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
				var logs syncBuffer
				e.p.log = slog.New(slog.NewTextHandler(&logs, nil))
				other := e.open(t, "blocker", KindTerminal)
				otherClient, cut := e.runTerminal(t, other)
				s, client, done := runGated(t, e, "echo")
				readText(t, client, "win=80x24\n")
				ch <- fail
				readText(t, client, "Session closed: session gate failed\r\n")
				<-done
				assert.Equal(t, []string{"error"}, e.endedWith(s.ID))
				assert.Contains(t, logs.String(), "session: gate failed")
				assert.NotContains(t, logs.String(), "session: connector failed", "the gate ended it, not its connector")
				select {
				case <-cut:
					t.Fatal("the session next to it ended")
				default:
				}
				e.p.active.Terminate(other.ID, "terminated")
				readText(t, otherClient, "Session closed: terminated\r\n")
			})
		})
	}
}

func TestTwoGatesNeedBothStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := steps(doStart), steps(doWait(waitLine))
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(first)})
		e.p.cfg.Runtime.AddGate((&testGate{on: "echo", admit: scripted(second)}).gate())
		_, client, _ := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")
		silent(t, client, time.Second)
		second <- doStart
		readText(t, client, "win=80x24\n")
		first <- doPause("first")
		readText(t, client, "\r\nSession paused: first\r\n")
		second <- doPause("second")
		synctest.Wait()
		first <- doResume
		silent(t, client, time.Second) // the second still holds it
		second <- doResume
		readText(t, client, "Session resumed\r\n")
	})
}

func TestPauseHoldsBothDirections(t *testing.T) {
	t.Run("exec", func(t *testing.T) { synctest.Test(t, pauseHoldsExec) })
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doStart)
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		s, client, _ := runGated(t, e, "echo")
		readText(t, client, "win=80x24\n")
		ch <- doPause("r")
		readText(t, client, "\r\nSession paused: r\r\n")
		go func() { _, _ = client.Write([]byte("abc")) }()
		silent(t, client, 500*time.Millisecond) // the target got no input, so echoed nothing

		// the target's output waits as well
		wrote := make(chan struct{})
		go func() { _, _ = s.Terminal.Write([]byte("out")); close(wrote) }()
		synctest.Wait()
		select {
		case <-wrote:
			t.Fatal("output passed the pause")
		default:
		}
		ch <- doResume
		readText(t, client, "Session resumed\r\n")
		got := make([]byte, 6)
		require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Minute)))
		_, err := io.ReadFull(client, got)
		require.NoError(t, err)
		assert.Contains(t, []string{"abcout", "outabc"}, string(got), "held, not lost")
	})
}

// pauseHoldsExec: a paused exec reads no input and writes no output until
// the resume, then both pass.
func pauseHoldsExec(t *testing.T) {
	g := newGateRun(t.Context(), 1, false)
	g.holdIdle = func() func() { return func() {} }
	var out, errOut syncBuffer
	s := &Session{Kind: KindExec, Exec: &Exec{Stdin: strings.NewReader("abc"), Stdout: &out, Stderr: &errOut}}
	g.wrap(t.Context(), s)
	g.pause(0, true, "r")
	read := make(chan string, 1)
	go func() { b, _ := io.ReadAll(s.Exec.Stdin); read <- string(b) }()
	go func() { _, _ = s.Exec.Stdout.Write([]byte("out")) }()
	go func() { _, _ = s.Exec.Stderr.Write([]byte("err")) }()
	synctest.Wait()
	assert.Empty(t, read, "the target got no input")
	assert.Empty(t, out.String()+errOut.String(), "the client got no output")
	g.pause(0, false, "")
	assert.Equal(t, "abc", <-read, "held, not lost")
	synctest.Wait()
	assert.Equal(t, []string{"out", "err"}, []string{out.String(), errOut.String()})
	g.stop()
}

func TestTerminateAfterStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doStart)
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		s, client, done := runGated(t, e, "echo")
		readText(t, client, "win=80x24\n")
		ch <- doTerminate("terminated by moderator")
		readText(t, client, "Session closed: terminated by moderator\r\n")
		<-done
		assert.Equal(t, []string{"terminated"}, e.endedWith(s.ID))
	})
}

// TestGateRefuseWhileWaiting: a refusal while the session waits tells a
// terminal its text and a stream through its connector, and ends it
// gate_denied; the stream was told to wait first.
func TestGateRefuseWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doWait(waitLine))
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		s, client, done := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")
		ch <- doTerminate("moderation timed out: no moderator joined")
		readText(t, client, "moderation timed out: no moderator joined\r\n")
		<-done
		assert.Equal(t, []string{endGateDenied}, e.endedWith(s.ID))
		assert.Contains(t, e.metrics(t), `werbot_gateway_gate_denied_total{reason="denied"} 1`)
	})

	t.Run("stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			withWaitConn(t)
			ch := steps(doWait("w"))
			e, _ := newGateEnv(t, &testGate{on: "pre", admit: scripted(ch)})
			r := e.req("pre", KindStream)
			r.Target = "10.0.0.1:5432"
			client, server := net.Pipe()
			defer client.Close() //nolint:errcheck // test pipe
			go func() { _, _ = client.Write([]byte("startup!")) }()
			r.Accept = func() (io.ReadWriteCloser, error) { return server, nil }
			s, err := e.p.Open(t.Context(), r)
			require.NoError(t, err)
			c, _ := LookupConnector("prequery")
			done := make(chan struct{})
			go func() { defer close(done); _ = e.p.Run(t.Context(), s, c) }()
			synctest.Wait()
			ch <- doWait("w2")
			synctest.Wait()
			ch <- doTerminate("no")
			<-done
			assert.Equal(t, []string{"wait:w", "wait:w2", "refuse:no"}, toldTo(s.ID))
			assert.Equal(t, []string{endGateDenied}, e.endedWith(s.ID))
		})
	})
}
