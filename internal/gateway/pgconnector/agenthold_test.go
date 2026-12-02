package pgconnector

import (
	"bufio"
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// retryText is the refusal of an agent's write held past agentHoldWait.
const retryText = "werbot: approval required " + approvalID + ": " + approvalURL + "; rerun after approval"

// shortHold shrinks agentHoldWait to d for the test.
func shortHold(t *testing.T, d time.Duration) {
	prev := agentHoldWait
	agentHoldWait = d
	t.Cleanup(func() { agentHoldWait = prev })
}

// The gateway ends an agent's hold when db_query stops waiting for it: a
// different value brings back two clocks deciding one write.
func TestAgentHoldWaitIsQueryWait(t *testing.T) {
	assert.Equal(t, dbquery.PendingAfter, agentHoldWait)
}

// One decision ends an agent's hold: an approval before agentHoldWait allows
// the write, one after it finds the write refused with the retry text, and
// an approval landing at the deadline gets exactly one of the two, never a
// write that runs after its refusal.
func TestAgentHoldDecidesOnce(t *testing.T) {
	for _, tc := range []struct {
		name          string
		after         time.Duration // the approval lands after
		allow, refuse bool          // the outcomes it may get
	}{
		{"before", agentHoldWait - time.Second, true, false},
		{"at", agentHoldWait, true, true},
		{"after", agentHoldWait + time.Second, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				v, err := heldFor(t, tc.after)
				require.NoError(t, err)
				retry := !v.Allow && v.Message == dbproxy.RetryMessage(approvalID, approvalURL)
				require.True(t, v.Allow != retry, "exactly one outcome: %+v", v)
				assert.True(t, v.Allow && tc.allow || retry && tc.refuse, "%+v", v)
			}
		})
	}
}

// heldFor runs the hold of an agent's write whose approval lands after d.
func heldFor(t *testing.T, d time.Duration) (v dbproxy.Verdict, err error) {
	synctest.Test(t, func(t *testing.T) {
		h, rec := newHooks(agentLimits())
		rec.gate = make(chan struct{})
		go func() { time.Sleep(d); close(rec.gate) }()
		defer func() { <-rec.gate }() // the approval lands after a refusal too
		g := dbproxy.NewGuard(&gateway.Session{Recording: &connectortest.MemRecording{}}, h, dbproxy.GuardConfig{Type: "postgres", Dialect: dialect{}})
		defer g.Close()
		c := &clientSide{ctx: t.Context(), g: g, out: &clientWriter{w: bufio.NewWriter(io.Discard)}}
		v, err = c.agentHold(dbproxy.Op{Kind: "query", Text: update},
			dbproxy.Verdict{Obligations: []string{gateway.ObligationApproval}, Classes: []string{"write"}})
	})
	return v, err
}

// An agent's write held past agentHoldWait is refused with the retry text,
// as it is, and dropped: an approval after it never runs it, and the
// session lives.
func TestAgentWriteRefusedAfterHoldWait(t *testing.T) {
	warm(t)
	shortHold(t, 200*time.Millisecond)
	cfg, ro, rw, owner := agentDB(t)
	p, rec := agentProxy(t, cfg, ro, rw)
	rec.gate = make(chan struct{})
	var notices []string
	conn := clientOf(t, p, cfg.GetDatabase(), &notices, nil)
	_, err := conn.Exec(t.Context(), update).ReadAll()
	pe := pgErr(t, err)
	assert.Equal(t, "42501", pe.Code)
	assert.Equal(t, retryText, pe.Message, "the retry text goes as it is: db_query answers pending_approval")
	assert.Equal(t, []string{waitingNotice}, notices)
	close(rec.gate) // the approval lands after the refusal

	assert.Equal(t, "1", value(t, conn, "select a from t"), "the session lives")
	_, writes := rec.asked()
	assert.Empty(t, writes, "the refused write never asks for its credential")
	assert.Equal(t, "1", value(t, owner, "select a from t"), "the refused write never runs")
}

// A hold that passes agentHoldWait before the server named an approval is
// refused as unavailable: there is no approval to run it again with.
func TestAgentHoldWithoutTicket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newHooks(agentLimits())
		h.Approve = func(ctx context.Context, _ gateway.ApprovalInput, _ func(id, url string, timeout time.Duration) error) error {
			<-ctx.Done() // the request never reaches the server
			return ctx.Err()
		}
		g := dbproxy.NewGuard(&gateway.Session{Recording: &connectortest.MemRecording{}}, h, dbproxy.GuardConfig{Type: "postgres", Dialect: dialect{}})
		defer g.Close()
		c := &clientSide{ctx: t.Context(), g: g, out: &clientWriter{w: bufio.NewWriter(io.Discard)}}
		v, err := c.agentHold(dbproxy.Op{Kind: "query", Text: update},
			dbproxy.Verdict{Obligations: []string{gateway.ObligationApproval}, Classes: []string{"write"}})
		require.NoError(t, err)
		assert.False(t, v.Allow)
		assert.Equal(t, dbproxy.ApprovalUnavailable, v.Message)
	})
}
