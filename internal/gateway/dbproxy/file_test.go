package dbproxy_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// fileGuard is a Guard of e for SFTP operations: action ssh.sftp, no dialect.
func fileGuard(t *testing.T, e *env) *dbproxy.Guard {
	t.Helper()
	g := dbproxy.NewGuard(&gateway.Session{Recording: e.sink}, e.hooks(),
		dbproxy.GuardConfig{Type: "ssh", Action: "ssh.sftp", Metrics: e.reg})
	t.Cleanup(g.Close)
	return g
}

// fileOp is an open of /srv/a for writing whose path hits rule p1.
func fileOp() dbproxy.Op {
	return dbproxy.Op{Kind: "file", Text: "open /srv/a", Classes: []string{"write"}, SFTPOp: "open",
		Paths: []string{"/srv/a"}, PathHits: []string{"p1"}, PathOutside: []string{"p2"}}
}

// denyPathHit denies every request whose path hits contain p1, with
// obligation when set.
func denyPathHit(obligation string) func(gateway.AccessRequest) gateway.Decision {
	return func(r gateway.AccessRequest) gateway.Decision {
		for _, h := range r.PathHits {
			if h == "p1" && (obligation == "" || !r.ApprovalGranted) {
				d := gateway.Decision{Reasons: []string{"path:p1"}}
				if obligation != "" {
					d.Obligations = []string{obligation}
				}
				return d
			}
		}
		return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
	}
}

// Ruling G10: a file op carries its classes, operation and paths to the PDP,
// never through the dialect or the decision cache.
func TestGuardFileOp(t *testing.T) {
	e := newEnv(rules)
	g := fileGuard(t, e)
	v := check(t, g, fileOp())
	require.True(t, v.Allow)
	assert.Equal(t, []string{"write"}, v.Classes)
	ds := e.pdp.decisions()
	require.Len(t, ds, 1)
	assert.Equal(t, gateway.AccessRequest{Action: "ssh.sftp", Kind: gateway.KindStream, Command: "open /srv/a",
		Classes: []string{"write"}, SFTPOp: "open", Paths: []string{"/srv/a"}, PathHits: []string{"p1"},
		PathOutside: []string{"p2"}}, ds[0])
	assert.Zero(t, e.dialect.calls.Load(), "a file op is never classified by the dialect")

	check(t, g, fileOp())
	assert.Len(t, e.pdp.decisions(), 2, "no decision cache: the same op is decided again")
}

// Ruling G10: a person whose snapshot has no operation rule still has every
// file op decided: a path rule may deny it.
func TestGuardFileNoFastPath(t *testing.T) {
	e := newEnv(gateway.QueryProfile{})
	e.pdp.rule = denyPathHit("")
	g := fileGuard(t, e)
	v := check(t, g, fileOp())
	assert.False(t, v.Allow, "the path rule denies")
	assert.Equal(t, "not allowed (write)", v.Message)
	assert.Equal(t, []string{"path:p1"}, v.PolicyIDs)
	assert.Len(t, e.pdp.decisions(), 1, "the PDP decides despite a profile without rules")
	require.Len(t, e.denials, 1)
	assert.Equal(t, gateway.ApprovalInput{Command: "open /srv/a", Classes: []string{"write"}, Reasons: []string{"path:p1"}}, e.denials[0])
}

func TestGuardFileOpNoClasses(t *testing.T) {
	e := newEnv(rules)
	g := fileGuard(t, e)
	op := fileOp()
	op.Classes = nil
	assert.Equal(t, []string{"opaque"}, check(t, g, op).Classes)
	assert.Equal(t, []string{"opaque"}, e.pdp.decisions()[0].Classes)
}

// The approval of a file op shows its text and is decided again with the
// same operation and paths.
func TestGuardFileApprove(t *testing.T) {
	e := newEnv(rules)
	e.pdp.rule = denyPathHit(gateway.ObligationApproval)
	e.approve = approveWith(nil, 5*time.Minute)
	g := fileGuard(t, e)
	v, err := approve(t, g, fileOp(), func(string, string, time.Duration) error { return nil })
	require.NoError(t, err)
	assert.True(t, v.Allow)
	assert.Equal(t, "a1", v.ApprovalID)
	assert.Equal(t, []gateway.ApprovalInput{{Command: "open /srv/a", Classes: []string{"write"}, Reasons: []string{"path:p1"}}}, e.approved)
	ds := e.pdp.decisions()
	require.Len(t, ds, 2)
	last := ds[1]
	assert.True(t, last.ApprovalGranted)
	assert.Equal(t, "open", last.SFTPOp)
	assert.Equal(t, []string{"/srv/a"}, last.Paths)
	assert.Equal(t, []string{"p1"}, last.PathHits)
	assert.Equal(t, []string{"p2"}, last.PathOutside)

	e.pdp.rule = denyPathHit("")
	e.approve = approveWith(nil, 0)
	v, err = g.Approve(t.Context(), fileOp(), dbproxy.Verdict{Obligations: []string{"approval"}, Classes: []string{"write"}},
		func(string, string, time.Duration) error { return nil })
	require.NoError(t, err)
	assert.False(t, v.Allow, "a rule that came during the approval still denies")
}

// Ruling G10: approvers read the file op's text, without a database line.
func TestApprovalTextFile(t *testing.T) {
	op := fileOp()
	op.DB = "app"
	assert.Equal(t, "open /srv/a", dbproxy.ApprovalText(op))
	op.Text = "rename /srv/a -> /srv/b"
	assert.Equal(t, "rename /srv/a -> /srv/b", dbproxy.ApprovalText(op))
}

// An unavailable approval server refuses with the shared text.
func TestApprovalUnavailableText(t *testing.T) {
	assert.Equal(t, "approval unavailable, try again later", dbproxy.ApprovalUnavailable)
}
