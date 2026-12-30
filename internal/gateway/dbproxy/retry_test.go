package dbproxy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// fakeApprover answers every request with its ticket or err and records it;
// before runs first when set.
type fakeApprover struct {
	ticket gateway.ApprovalTicket
	err    error
	before func()
	asked  []gateway.ApprovalInput
}

func (a *fakeApprover) RequestApproval(_ context.Context, command string, classes, reasons []string) (gateway.ApprovalTicket, error) {
	a.asked = append(a.asked, gateway.ApprovalInput{Command: command, Classes: classes, Reasons: reasons})
	if a.before != nil {
		a.before()
	}
	return a.ticket, a.err
}

const retryURL = "https://werbot.test/requests?id=a1"

// retryEnv asks for an approval of write operations in retry mode.
func retryEnv(t *testing.T, status string) (*env, *fakeApprover, *dbproxy.Guard) {
	t.Helper()
	e := newEnv(rules)
	e.dialect.res["update t set a = 1"] = result(cWrite, []string{"t"}, []string{"t"})
	e.dialect.res["update t set a = ?"] = result(cWrite, []string{"t"}, []string{"t"})
	e.pdp.rule = denyClasses("ask ops", "approval", "write")
	a := &fakeApprover{ticket: gateway.ApprovalTicket{ID: "a1", URL: retryURL, Status: status}}
	e.approver = a
	return e, a, e.guard(t)
}

// retry checks op, which needs an approval, and asks for it in retry mode.
func retry(t *testing.T, g *dbproxy.Guard, op dbproxy.Op) dbproxy.Verdict {
	t.Helper()
	v := check(t, g, op)
	require.Equal(t, []string{"approval"}, v.Obligations)
	return g.RetryApproval(t.Context(), op, v)
}

func TestRetryApprovalPending(t *testing.T) {
	_, a, g := retryEnv(t, "pending")
	v := retry(t, g, query("update t set a = 1"))
	assert.False(t, v.Allow)
	assert.Nil(t, v.Obligations)
	assert.Equal(t, "a1", v.ApprovalID)
	assert.Equal(t, retryURL, v.ApprovalURL)
	assert.Equal(t, "werbot: approval required a1: https://werbot.test/requests?id=a1; rerun after approval", v.Message)
	assert.Equal(t, v.Message, dbproxy.RetryMessage("a1", retryURL))
	assert.Equal(t, []gateway.ApprovalInput{{Command: "-- database: app\nupdate t set a = 1", Classes: []string{"write"},
		Reasons: []string{"command:r1"}}}, a.asked)
}

func TestRetryApprovalApproved(t *testing.T) {
	e, a, g := retryEnv(t, "approved")
	v := retry(t, g, query("update t set a = 1"))
	assert.Equal(t, dbproxy.Verdict{Allow: true, Classes: []string{"write"}, Tables: []string{"t"}, WriteTables: []string{"t"},
		PolicyIDs: []string{"binding:b"}, ApprovalID: "a1", ApprovalURL: retryURL}, v)
	ds := e.pdp.decisions()
	assert.True(t, ds[len(ds)-1].ApprovalGranted, "decided again with the approval")

	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = ?", DB: "app"})
	g.Name("1")
	exec := dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "1", DB: "app", Params: []string{"5"}}
	require.True(t, retry(t, g, exec).Allow)
	assert.True(t, check(t, g, exec).Allow, "the approved statement covers its executes with the same parameters")
	assert.Len(t, a.asked, 2)
}

// An approval granted before is decided again: a rule that came meanwhile
// denies, and the Verdict carries no ticket (it is no pending retry).
func TestRetryApprovalApprovedDecidesAgain(t *testing.T) {
	e, a, g := retryEnv(t, "approved")
	a.before = func() { e.pdp.set(denyClasses("change freeze", "", "write")) }
	v := retry(t, g, query("update t set a = 1"))
	assert.False(t, v.Allow)
	assert.Equal(t, "change freeze", v.Message)
	assert.Empty(t, v.ApprovalID)
	assert.Len(t, e.denials, 1)
}

func TestRetryApprovalPassThrough(t *testing.T) {
	_, a, g := retryEnv(t, "approved")
	for _, v := range []dbproxy.Verdict{
		{Allow: true, Classes: []string{"read"}},
		{Message: "not allowed (write)", Classes: []string{"write"}},
		{Obligations: []string{"mfa"}, Message: "mfa", Classes: []string{"write"}},
		{Obligations: []string{"approval", "mfa"}, Classes: []string{"write"}},
	} {
		assert.Equal(t, v, g.RetryApproval(t.Context(), query("update t set a = 1"), v))
	}
	assert.Empty(t, a.asked, "the Approver is not asked")
}

func TestRetryApprovalUnavailable(t *testing.T) {
	_, a, g := retryEnv(t, "pending")
	a.err = errors.New("server unreachable")
	v := retry(t, g, query("update t set a = 1"))
	assert.False(t, v.Allow)
	assert.Nil(t, v.Obligations)
	assert.Equal(t, "approval unavailable, try again later", v.Message)
	assert.Empty(t, v.ApprovalID)

	e := newEnv(rules)
	e.dialect.res["update t set a = 1"] = result(cWrite, nil, nil)
	e.pdp.rule = denyClasses("ask ops", "approval", "write")
	v = retry(t, e.guard(t), query("update t set a = 1"))
	assert.False(t, v.Allow, "a session without an Approver denies")
	assert.Equal(t, "approval unavailable, try again later", v.Message)
}

// Past the limit of approval requests the operation does not run, and its text does not say
// that somebody denied it; the next request may pass.
func TestRetryApprovalLimited(t *testing.T) {
	_, a, g := retryEnv(t, "approved")
	a.err = gateway.ErrTooManyApprovals
	v := retry(t, g, query("update t set a = 1"))
	assert.False(t, v.Allow)
	assert.Empty(t, v.ApprovalID)
	assert.Equal(t, "werbot: query not run: too many approval requests, try again in a minute", dbproxy.DeniedText(v))
	assert.Equal(t, "werbot: query denied: approval denied", dbproxy.DeniedText(dbproxy.Refused(v, "approval denied")))
	a.err = nil
	assert.True(t, retry(t, g, query("update t set a = 1")).Allow)
}

func TestRetryApprovalTooLong(t *testing.T) {
	e, a, g := retryEnv(t, "approved")
	long := "update t set a = '" + strings.Repeat("x", 16384) + "'"
	e.dialect.res[long] = result(cWrite, nil, nil)
	v := retry(t, g, query(long))
	assert.False(t, v.Allow)
	assert.Equal(t, "query too long to approve (16384 bytes)", v.Message)

	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = ?", DB: "app"})
	g.Name("1")
	for _, params := range [][]string{{strings.Repeat("y", 16384)}, {"1", dbproxy.Truncated}} {
		v = retry(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "1", DB: "app", Params: params})
		assert.False(t, v.Allow)
		assert.Equal(t, "query too long to approve (16384 bytes)", v.Message, "the bound covers the parameters; a cut display is never approved")
	}
	assert.Empty(t, a.asked, "no approval request")
}

// An execute whose statement the Guard does not know is never approvable.
func TestRetryApprovalUnknownStatement(t *testing.T) {
	e, a, g := retryEnv(t, "approved")
	e.pdp.set(denyClasses("ask", "approval", "write", "opaque"))
	v := retry(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "9", DB: "app"})
	assert.False(t, v.Allow)
	assert.Equal(t, "not allowed (opaque)", v.Message)
	assert.Empty(t, a.asked)
}

// The approvers read ApprovalText: the database line and, for an execute,
// the parameters as the querylog shows them.
func TestRetryApprovalApprovalText(t *testing.T) {
	_, a, g := retryEnv(t, "pending")
	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = ?", DB: "app"})
	g.Name("1")
	exec := dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "1", DB: "app", Params: []string{"42", "'x'"}}
	retry(t, g, exec)
	other := exec
	other.Params = []string{"43", "'x'"}
	retry(t, g, other)
	require.Len(t, a.asked, 2)
	assert.Equal(t, "-- database: app\nupdate t set a = ?\n-- params: [\"42\",\"'x'\"]", a.asked[0].Command)
	assert.Equal(t, dbproxy.ApprovalText(exec), a.asked[0].Command)
	assert.Equal(t, dbproxy.ApprovalText(other), a.asked[1].Command, "other parameters are another text")
}
