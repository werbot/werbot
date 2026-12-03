package gateway

import (
	"bytes"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

const (
	agentWaitNotice = "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/requests/a1\r\n"
	agentRetryText  = "Approval required a1: https://werbot.test/requests/a1; rerun after approval"
)

// The gateway ends an agent's wait when ssh_exec and db_query stop waiting
// for it: a different value brings back two clocks deciding one operation.
func TestAgentHoldWaitIsQueryWait(t *testing.T) {
	assert.Equal(t, dbquery.PendingAfter, AgentHoldWait)
}

// A pending refusal is no denial: it is never reported, and a refused
// relay stream closes "denied" like a refused Open.
func TestApprovalPendingNotADenial(t *testing.T) {
	err := &ApprovalPendingError{ID: "a1", URL: "https://werbot.test/requests/a1"}
	assert.Empty(t, denialReason(err))
	assert.False(t, agentPolicyDenial(err))
	assert.Equal(t, "denied", streamCloseReason(err))
}

// One decision ends an agent's approval wait: an approval before
// AgentHoldWait runs the command, one after it finds the command refused
// with the rerun text, and an approval landing at the deadline gets exactly
// one of the two, never a command that starts after its refusal.
func TestAgentApprovalHoldDecidesOnce(t *testing.T) {
	for _, tc := range []struct {
		name          string
		after         time.Duration // the approval lands after
		allow, refuse bool          // the outcomes it may get
	}{
		{"before", AgentHoldWait - time.Second, true, false},
		{"at", AgentHoldWait, true, true},
		{"after", AgentHoldWait + time.Second, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 30 {
				ran, refused := agentHeldFor(t, tc.after)
				require.True(t, ran != refused, "exactly one outcome")
				assert.True(t, ran && tc.allow || refused && tc.refuse, "ran %v, refused %v", ran, refused)
			}
		})
	}
}

// heldOutcome is how an agent's held write command ended.
type heldOutcome struct {
	err     error
	starts  int
	notice  string
	denials int
	readAt  bool // the decision was read: a status read at or after it landed
}

// agentHeld opens an agent's write command whose approval is decided status
// after d and waits until then.
func agentHeld(t *testing.T, d time.Duration, status string) (o heldOutcome) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := newAgentEnv(t)
		e.f.setPolicy(agentPolicy(t, e.m, agentApprovalPolicies, nil, testAgent{"a1", "u1", "active"}))
		appr := &fakeApprovals{ttl: 5 * time.Minute, statuses: []string{"pending"}}
		e.f.with(func(f *fakeControl) { f.approvals = appr })
		decided := make(chan struct{})
		at := time.Now().Add(d)
		time.AfterFunc(d, func() { appr.decide(status); close(decided) })
		var notice bytes.Buffer
		_, _, o.err = e.openWrite(t.Context(), &notice)
		<-decided
		synctest.Wait()
		o.starts, o.notice, o.denials = e.startCalls(), notice.String(), len(e.p.denials.take())
		appr.mu.Lock()
		o.readAt = len(appr.gets) > 0 && !appr.gets[len(appr.gets)-1].Before(at)
		appr.mu.Unlock()
	})
	return o
}

// agentHeldFor reports whether an agent's write command whose approval
// lands after d started, and whether the agent read the rerun refusal.
func agentHeldFor(t *testing.T, d time.Duration) (ran, refused bool) {
	o := agentHeld(t, d, "approved")
	ran = o.err == nil && o.starts == 1
	if pe, ok := errors.AsType[*ApprovalPendingError](o.err); ok {
		refused = o.starts == 0 && pe.Error() == agentRetryText && CommandErrorText(o.err) == agentRetryText && noticed(o.err)
		assert.Equal(t, agentWaitNotice, o.notice, "no Approved line after a refusal")
		assert.Zero(t, o.denials, "a pending refusal is no denial")
	}
	return ran, refused
}

// A denial the gateway reads at the hold deadline stays a denial: only a
// wait the deadline itself ended is the rerun refusal; nothing starts.
func TestAgentDenialAtHoldDeadline(t *testing.T) {
	// readAt holds only while AgentHoldWait is not a multiple of approvalPollInterval (15 s): no poll read lands at the deadline.
	for range 200 {
		o := agentHeld(t, AgentHoldWait, "denied")
		require.Zero(t, o.starts)
		if o.readAt {
			require.ErrorIs(t, o.err, ErrApprovalDenied, "a denial read in time never becomes pending")
			continue
		}
		_, pending := errors.AsType[*ApprovalPendingError](o.err)
		require.True(t, pending, "a wait the deadline ended before the read is pending: %v", o.err)
	}
}

// A person's command waits for its approval past AgentHoldWait, up to the
// approval's own timeout, as before.
func TestPersonApprovalWaitsPastAgentHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, a := newApprovalEnv(t, "")
		time.AfterFunc(2*AgentHoldWait, func() { a.decide("approved") })
		_, took, err := e.openWrite(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, 2*AgentHoldWait, took)
		assert.Equal(t, 1, e.startCalls())
	})
}

// Over the remote /mcp relay the refusal reads as on SSH: the notice, the
// rerun text and exit code 1 on the exec frames; the stream closes
// "denied" and no session starts.
func TestWebFrontExecApprovalPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		appr := &fakeApprovals{ttl: 5 * time.Minute, statuses: []string{"pending"}}
		w.f.with(func(f *fakeControl) { f.approvals = appr })
		st := w.open(t, execTicket("mkdir x", uuid.Nil))
		time.Sleep(AgentHoldWait)
		synctest.Wait()
		assert.Equal(t, "denied", st.closedWith(t))
		assert.Equal(t, execOut{stderr: agentWaitNotice + agentRetryText + "\r\n", codes: []int32{1}}, readExecFrames(t, []byte(st.output())))
		assert.Zero(t, w.startCalls())
		appr.decide("approved") // after the refusal
		synctest.Wait()
		assert.Zero(t, w.startCalls(), "the refused command never runs")
	})
}
