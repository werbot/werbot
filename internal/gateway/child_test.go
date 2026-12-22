package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

// endsWithin fails when ctx does not end within a second, the time a child has
// to end with its parent.
func endsWithin(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the child's context did not end")
	}
}

// A child is a session of its own under its parent: its streams are recorded as
// an asciicast and counted, its exit status goes with its end.
func TestChildSessionLifecycle(t *testing.T) {
	t.Run("exec", func(t *testing.T) {
		e := newChildEnv(t)
		var out, errOut syncBuffer
		ctx, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Target: "default/web/app", Command: "id -u",
			Stdin: strings.NewReader("in"), Stdout: &out, Stderr: &errOut})
		require.NoError(t, err)
		require.Equal(t, []childStart{{KindExec, "default/web/app", "id -u", startArgs{Front: "https", Transport: "ws", ParentID: e.parent.ID}}}, e.ctl.childStarts())
		assert.True(t, e.inHeartbeat(s.ID))
		assert.Equal(t, [2]string{"id -u", "id -u"}, [2]string{s.Command, s.Exec.Command})
		assert.Empty(t, s.Secret, "the credential stays with the parent")

		in, err := io.ReadAll(s.Exec.Stdin)
		require.NoError(t, err)
		assert.Equal(t, "in", string(in))
		_, _ = io.WriteString(s.Exec.Stdout, "0\n")
		_, _ = io.WriteString(s.Exec.Stderr, "warn\n")
		s.Exec.SetExitStatus(3)
		c := e.p.active.countersOf(s.ID)
		assert.Equal(t, [4]int64{2, 7}, c.load())
		last := c.last.Load()
		Touch(ctx)
		assert.Greater(t, c.last.Load(), last, "what passes beside its streams can mark it active")
		end(nil)
		assert.Equal(t, [2]string{"0\n", "warn\n"}, [2]string{out.String(), errOut.String()})
		cast := e.cast(s.ID)
		assert.Equal(t, connector.RecordAsciicast, cast.format, "whatever the parent's type records")
		assert.Equal(t, []string{"i:in", "o:0\n", "o:warn\n"}, cast.seen())
		requireEnds(t, e.f, s.ID, "closed")
		require.NotNil(t, endResult(s.ID).ExitCode)
		assert.Equal(t, int32(3), *endResult(s.ID).ExitCode)
		assert.NoError(t, ctx.Err(), "an end of its own is no cut")

		end(errors.New("again"))
		assert.Equal(t, []string{"closed"}, e.f.endsOf(s.ID), "a second end does nothing")
		_, err = s.Exec.Stdout.Write([]byte("late"))
		require.ErrorIs(t, err, io.ErrClosedPipe, "nothing passes unrecorded after the end")
		_, err = s.Exec.Stdin.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.ErrClosedPipe)
		assert.Equal(t, "0\n", out.String())
		assert.Equal(t, http.StatusOK, getPath(e.parent.HTTP.Handler, "/").Code, "the parent goes on")
		assert.Equal(t, 1, e.p.active.used(), "the slot is free")
	})
	t.Run("terminal", func(t *testing.T) {
		e := newChildEnv(t)
		var out syncBuffer
		_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindTerminal, Command: "sh", Window: Window{120, 40},
			Stdin: strings.NewReader("ls\n"), Stdout: &out})
		require.NoError(t, err)
		assert.Equal(t, Window{120, 40}, s.Terminal.Window)
		_, err = io.ReadAll(s.Terminal)
		require.NoError(t, err)
		_, _ = io.WriteString(s.Terminal, "bin\r\n")
		s.Recording.Resize(80, 24)
		s.Terminal.SetExitStatus(130)
		end(nil)
		assert.Equal(t, "bin\r\n", out.String())
		assert.Equal(t, []string{"i:ls\n", "o:bin\r\n", "r:80x24"}, e.cast(s.ID).seen())
		requireEnds(t, e.f, s.ID, "closed")
		require.NotNil(t, endResult(s.ID).ExitCode)
		assert.Equal(t, int32(130), *endResult(s.ID).ExitCode)
	})
	t.Run("a failure", func(t *testing.T) {
		e := newChildEnv(t)
		_, s, end := e.child(t, &syncBuffer{})
		end(errors.New("upstream broke"))
		requireEnds(t, e.f, s.ID, "error")
		assert.Contains(t, e.log.String(), "upstream broke")
	})
	t.Run("no streams", func(t *testing.T) {
		e := newChildEnv(t)
		_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id"})
		require.NoError(t, err)
		_, err = s.Exec.Stdin.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
		_, err = s.Exec.Stderr.Write([]byte("x"))
		require.NoError(t, err)
		end(nil)
	})
}

// The end of the parent, of its request or of the child itself ends the child,
// with the reason of the one that ended it; only the first ends the parent.
func TestChildTerminatedWithParent(t *testing.T) {
	t.Run("the child", func(t *testing.T) {
		e := newChildEnv(t)
		ctx, s, end := e.child(t, &syncBuffer{})
		_, other, _ := e.child(t, &syncBuffer{})
		e.p.active.Terminate(s.ID, "terminated")
		endsWithin(ctx, t)
		assert.EqualError(t, context.Cause(ctx), "terminated", "the reason for the client")
		_, err := s.Exec.Stdout.Write([]byte("late"))
		require.EqualError(t, err, "terminated")
		_, err = s.Exec.Stdin.Read(make([]byte, 4))
		require.EqualError(t, err, "terminated")
		assert.Empty(t, e.cast(s.ID).seen(), "what does not pass is not recorded")
		end(nil)
		requireEnds(t, e.f, s.ID, "terminated")
		assert.True(t, e.inHeartbeat(other.ID), "a sibling goes on")
		assert.Equal(t, http.StatusOK, getPath(e.parent.HTTP.Handler, "/").Code, "the parent goes on")
	})
	t.Run("the parent", func(t *testing.T) {
		e := newChildEnv(t)
		ctx, s, end := e.child(t, &syncBuffer{}) // its own context outlives the parent
		e.p.active.Terminate(e.parent.ID, "terminated")
		endsWithin(ctx, t)
		_, err := s.Exec.Stdout.Write([]byte("late"))
		require.Error(t, err, "nothing passes once the child is cut")
		end(errors.New("cut"))
		<-e.done
		requireEnds(t, e.f, s.ID, "terminated")
		requireEnds(t, e.f, e.parent.ID, "terminated")
	})
	t.Run("the request", func(t *testing.T) {
		e := newChildEnv(t)
		rctx, leave := context.WithCancel(t.Context())
		ctx, s, _, err := e.parent.Child(rctx, ChildRequest{Kind: KindExec, Command: "id"})
		require.NoError(t, err)
		leave()
		endsWithin(ctx, t)
		requireEnds(t, e.f, s.ID, "closed") // also when nobody calls end
		assert.True(t, e.inHeartbeat(e.parent.ID), "the parent goes on")
	})
	t.Run("a stream that was served", func(t *testing.T) {
		e := newPipeEnv(t, 10)
		e.p.ctl = &childCtl{appCtl: &appCtl{fakeControl: e.f}}
		parent, err := e.p.Open(t.Context(), e.streamReq("fake"))
		require.NoError(t, err)
		var s *Session
		cut := make(chan struct{})
		conn := funcConn{typ: "fake", serve: func(ctx context.Context, parent *Session) error {
			cctx, child, end, err := parent.Child(ctx, anExec)
			if err != nil {
				return err
			}
			s = child
			go func() { defer close(cut); <-cctx.Done(); end(errors.New("the client left")) }()
			return nil
		}}
		require.NoError(t, e.p.Run(t.Context(), parent, conn))
		<-cut
		requireEnds(t, e.f, s.ID, "closed") // no failure of the child
	})
	t.Run("before it is served", func(t *testing.T) {
		e := newChildEnv(t)
		e.f.onStart = func(ctx context.Context) { // while the server starts it
			e.p.active.Terminate(e.parent.ID, "terminated")
			endsWithin(ctx, t)
		}
		_, s, _, err := e.parent.Child(t.Context(), anExec)
		require.NoError(t, err, "the server had answered")
		requireEnds(t, e.f, s.ID, "terminated")
		requireEnds(t, e.f, e.parent.ID, "terminated")
	})
}

// The end and the recording of a child are complete before those of its parent,
// also when the code that serves it never ends it. An ended parent opens none.
func TestChildEndsBeforeParent(t *testing.T) {
	e := newChildEnv(t)
	_, s, _, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id"})
	require.NoError(t, err)
	e.end(ErrLogout)
	<-e.done
	assert.Equal(t, []string{s.ID.String(), e.parent.ID.String()}, e.closed.all())
	requireEnds(t, e.f, s.ID, "logout")
	requireEnds(t, e.f, e.parent.ID, "logout")
	e.f.with(func(f *fakeControl) { assert.NotContains(t, f.events, "close-before-end") })
	assert.Zero(t, e.p.active.used())

	starts := len(e.ctl.childStarts())
	_, _, _, err = e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id"})
	require.ErrorIs(t, err, ErrParentEnded)
	assert.Len(t, e.ctl.childStarts(), starts, "the server is not asked")
}
