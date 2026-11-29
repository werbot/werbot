package gateway

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebFrontExec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		tool := uuid.New()
		st := w.open(t, execTicket("uname", tool))
		assert.Equal(t, "closed", st.closedWith(t))
		assert.Equal(t, execOut{stdout: "Linux\n", stderr: "w", codes: []int32{0}}, readExecFrames(t, []byte(st.output())))
		end := w.ended(t)
		assert.Equal(t, "closed", end.reason)
		assert.Equal(t, startArgs{Front: "web", Transport: "internal", RunID: w.m["run1"], ToolCall: tool}, sessionAgent(end.id),
			"StartSession carries the web front, the run and the tool call of the ticket")
		assert.Contains(t, w.lastStart(), browserIP.String(), "the PDP decides on the ticket's client IP")
		assert.NotContains(t, w.log.String(), "uname", "commands never reach the log")
	})
}

// An exec the PDP denies to the agent or to its sponsor reads as on SSH; the
// agent's denial counts toward the pause.
func TestWebFrontExecDenied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, a := newWebAgentEnv(t)
		st := w.open(t, execTicket("rm -rf /", uuid.Nil))
		assert.Equal(t, "denied", st.closedWith(t))
		out := readExecFrames(t, []byte(st.output()))
		assert.Equal(t, execOut{stderr: "Command denied: No rm\r\n", codes: []int32{1}}, out)
		got := a.recorded()
		require.Len(t, got, 1, "the denial is recorded for the run at once")
		assert.Equal(t, w.m["run1"], got[0].run)
		assert.Equal(t, "rm -rf /", got[0].command)

		// the agent's pass allows uname, the sponsor's no longer does: both must allow
		w.f.setPolicy(webAgentPolicy(t, w.m, `forbid (principal == Werbot::User::"u1", action, resource == Werbot::Resource::"rwx");`))
		st = w.open(t, execTicket("uname", uuid.Nil))
		assert.Equal(t, "denied", st.closedWith(t))
		assert.Equal(t, execOut{stderr: "Access denied\r\n", codes: []int32{1}}, readExecFrames(t, []byte(st.output())))
		assert.Zero(t, w.startCalls())
	})
}

// The approval wait is told on stderr; a stream the server closes while it
// waits ends the open: no session starts and the approval stays pending.
func TestWebFrontExecApprovalNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		appr := &fakeApprovals{ttl: 5 * time.Minute, statuses: []string{"pending"}}
		w.f.with(func(f *fakeControl) { f.approvals = appr })
		st := w.open(t, execTicket("mkdir x", uuid.Nil))
		synctest.Wait()
		assert.Equal(t, execOut{stderr: "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/requests/a1\r\n"},
			readExecFrames(t, []byte(st.output())))
		require.Len(t, appr.requests, 1)
		assert.Equal(t, w.m["run1"], appr.requests[0].AgentRunID)

		st.in <- browserClosed // the server gave up waiting (PendingAfter)
		st.closedWith(t)
		synctest.Wait()
		assert.Zero(t, w.startCalls(), "no session after the close")
		assert.Equal(t, 0, appr.waiting(), "the wait ended")
		assert.Len(t, appr.requests, 1, "the approval is not asked again or withdrawn")
	})
}

// Input class "how an exec ends": a server close of a running exec ends it
// closed without an exit frame; a gateway cut, a connector failure (told on
// stderr) and a command without exit status close with error, no exit frame.
func TestWebFrontExecEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		st := w.open(t, execTicket("sleep 30", uuid.Nil))
		synctest.Wait()
		id := w.session(t)
		st.in <- browserClosed
		st.closedWith(t)
		assert.Equal(t, []string{"closed"}, w.endedWith(id))
		assert.Empty(t, readExecFrames(t, []byte(st.output())).codes)

		st = w.open(t, execTicket("ls trap", uuid.Nil))
		synctest.Wait()
		id = w.session(t)
		w.p.active.Terminate(id, "terminated")
		assert.Equal(t, "error", st.closedWith(t), "a gateway cut")
		assert.Equal(t, []string{"terminated"}, w.endedWith(id))
		assert.Empty(t, readExecFrames(t, []byte(st.output())).codes, "a command cut short never reads as exited")

		for command, want := range map[string]execOut{"ls fail": {stderr: "Login to wx failed\r\n"}, "true": {}} {
			st = w.open(t, execTicket(command, uuid.Nil))
			assert.Equal(t, "error", st.closedWith(t), command)
			assert.Equal(t, want, readExecFrames(t, []byte(st.output())), command)
		}
	})
}

// Input class "how a stream ends": a PreSession that served the stream (a
// cancel request) closes it "closed" with no session; a connector failure
// and a gateway cut close it "error", as exec and terminal do.
func TestWebFrontStreamEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		st := w.open(t, streamTicket("prehandled", ""))
		assert.Equal(t, "closed", st.closedWith(t), "a handled cancel request")
		assert.Zero(t, w.startCalls())
		assert.Empty(t, w.p.denials.take(), "no refusal")

		st = w.open(t, streamTicket("wx", ""))
		assert.Equal(t, "error", st.closedWith(t), "a connector failure")
		assert.Equal(t, "error", w.ended(t).reason)

		st = w.open(t, streamTicket("pg", ""))
		synctest.Wait()
		id := w.session(t)
		w.p.active.Terminate(id, "terminated")
		assert.Equal(t, "error", st.closedWith(t), "a gateway cut")
		assert.Equal(t, []string{"terminated"}, w.endedWith(id))
	})
}

func TestWebFrontStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		st := w.open(t, streamTicket("pg", "10.0.0.5:5432"))
		synctest.Wait()
		id := w.session(t)
		assert.Equal(t, startArgs{Front: "web", Transport: "internal", RunID: w.m["run1"]}, sessionAgent(id))
		st.in <- frame{data: []byte("ping")}
		st.in <- frame{cols: 100, rows: 30} // a window means nothing to a stream
		st.in <- frame{data: []byte("pong")}
		synctest.Wait()
		assert.Equal(t, "pingpong", st.output(), "bytes come back as sent")
		st.in <- browserClosed
		assert.Equal(t, "closed", st.closedWith(t))
		assert.Equal(t, []string{"closed"}, w.endedWith(id))
	})
}

// A connector with PreSession runs it on the web stream: the request accepts
// the stream before StartSession.
func TestWebFrontStreamPreSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		st := w.open(t, streamTicket("pre", ""))
		st.in <- frame{data: []byte("startup!")}
		synctest.Wait()
		id := w.session(t)
		assert.Equal(t, "app", sessionAgent(id).DBName, "the PreSession chose the database")
		assert.Equal(t, "startup!", st.output(), "the peeked bytes reach the connector")
		st.in <- browserClosed
		assert.Equal(t, "closed", st.closedWith(t))
	})
}

// Input class "stream target": an empty ticket target is the resource name
// on its first endpoint port; any other goes through the endpoint check as
// given.
func TestWebFrontStreamDefaultTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		st := w.open(t, streamTicket("pg", ""))
		synctest.Wait()
		id := w.session(t)
		assert.Equal(t, uint16(5432), w.trackedReq(id).Port, "pg:5432")
		st.in <- browserClosed
		assert.Equal(t, "closed", st.closedWith(t))

		for _, target := range []string{"10.0.0.9:5432", "10.0.0.5:5433", "pg:0", "pg"} {
			st = w.open(t, streamTicket("pg", target))
			assert.Equal(t, "denied", st.closedWith(t), target)
			assert.Empty(t, st.output(), "%s: a refused stream gets no text", target)
		}
		assert.Equal(t, 1, w.startCalls())
	})
}

// Input class "request differs from its ticket": kind, resource, command,
// target, or no ticket at all → ErrDenied before the session starts. An
// agent's mismatch is a policy denial of its run, counted toward the pause
// (Ruling T7-a).
func TestWebTicketKindMismatch(t *testing.T) {
	w, a := newWebAgentEnv(t)
	r := webRequest(uuid.New(), w.f.user, time.Now(), execTicket("uname", uuid.Nil), KindExec)
	r.Command = "ls" // the agent's PDP passes allow it
	_, err := w.p.Open(t.Context(), r)
	require.ErrorIs(t, err, ErrDenied)
	got := a.recorded()
	require.Len(t, got, 1, "RecordDenial for the run at once")
	assert.Equal(t, w.m["run1"], got[0].run)
	assert.Equal(t, "ls", got[0].command)
	assert.Zero(t, w.startCalls())

	w.f.with(func(f *fakeControl) { f.user.Agent = nil }) // a person: the PDP allows each request
	u := w.f.user
	exec, stream := execTicket("uname", uuid.Nil), streamTicket("pg", "10.0.0.5:5432")
	open := func(wt WebTicket, kind Kind, edit func(*OpenRequest)) error {
		r := webRequest(uuid.New(), u, time.Now(), wt, kind)
		edit(&r)
		s, err := w.p.Open(t.Context(), r)
		if err == nil {
			w.p.abort(s)
		}
		return err
	}
	same := func(*OpenRequest) {}
	require.NoError(t, open(exec, KindExec, same))
	require.NoError(t, open(stream, KindStream, same))
	require.NoError(t, open(streamTicket("pg", ""), KindStream, func(r *OpenRequest) { r.Target = "pg:5432" }), "the default target")
	starts := w.startCalls()

	for name, err := range map[string]error{
		"kind":           open(stream, KindExec, same),
		"command":        open(exec, KindExec, func(r *OpenRequest) { r.Command = "ls" }),
		"resource":       open(exec, KindExec, func(r *OpenRequest) { r.Resource = "wy" }),
		"target":         open(stream, KindStream, func(r *OpenRequest) { r.Target = "pg:5432" }),
		"default target": open(streamTicket("pg", ""), KindStream, func(r *OpenRequest) { r.Target = "10.0.0.5:5432" }),
		"no ticket":      open(exec, KindExec, func(r *OpenRequest) { r.Handshake.User.Ticket = nil }),
	} {
		require.ErrorIs(t, err, ErrDenied, name)
	}
	assert.Equal(t, starts, w.startCalls(), "no session starts")
}
