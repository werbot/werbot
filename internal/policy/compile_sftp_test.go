package policy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sftpReq is an ssh.sftp operation of userID on resID with the given classes.
func sftpReq(op string, classes ...string) Request {
	r := req("10.1.2.3", "DE", "")
	r.Action, r.Kind, r.Command, r.SFTPOp, r.Classes = "ssh.sftp", "exec", op+" /srv/a", op, classes
	return r
}

func TestCompileSFTPBinding(t *testing.T) {
	d := authorize(t, snap(), sftpReq("open", "read"))
	assert.Equal(t, Decision{Allow: true, Reasons: []string{"binding:" + bindID.String()}}, d)

	bob := sftpReq("open", "read")
	bob.UserID = otherID
	assert.False(t, authorize(t, snap(), bob).Allow, "no binding")
}

// Command rules cover ssh.sftp like the exec actions (contract §3.7b).
func TestCompileSFTPCommandRule(t *testing.T) {
	s := execSnap(userRule(denyID, "deny", "no deletes", "destructive"))
	assert.Equal(t, Decision{Reasons: []string{"command:" + denyID.String()}, Message: "no deletes"},
		authorize(t, s, sftpReq("remove", "destructive")))
	assert.True(t, authorize(t, s, sftpReq("open", "read")).Allow)

	s = execSnap(userRule(apprID, "approval", "", "write"))
	d := authorize(t, s, sftpReq("mkdir", "write"))
	assert.False(t, d.Allow)
	assert.Equal(t, []string{ObligationApproval}, d.Obligations)
	granted := sftpReq("mkdir", "write")
	granted.ApprovalGranted = true
	assert.True(t, authorize(t, s, granted).Allow)
}

// Path rules cover ssh.sftp like the exec actions (contract §3.7b).
func TestCompileSFTPPathRule(t *testing.T) {
	withPaths := func(hits, outside []string) Request {
		r := sftpReq("open", "write")
		r.Paths, r.PathHits, r.PathOutside = []string{"/etc/hosts"}, hits, outside
		return r
	}
	only := pathSnap([]SnapshotPathRule{pathRule(pathOnlyID, "only", "write", "", "/srv/**")})
	assert.Equal(t, Decision{Reasons: []string{"path:" + pathOnlyID.String()}, Message: PathOutsideMessage},
		authorize(t, only, withPaths(nil, []string{pathOnlyID.String()})))
	assert.True(t, authorize(t, only, withPaths(nil, nil)).Allow)

	deny := pathSnap([]SnapshotPathRule{pathRule(pathDenyID, "deny", "any", "No /etc", "/etc/**")})
	assert.Equal(t, Decision{Reasons: []string{"path:" + pathDenyID.String()}, Message: "No /etc"},
		authorize(t, deny, withPaths([]string{pathDenyID.String()}, nil)))

	appr := pathSnap([]SnapshotPathRule{pathRule(pathApprID, "approval", "write", "", "/etc/**")})
	d := authorize(t, appr, withPaths([]string{pathApprID.String()}, nil))
	assert.False(t, d.Allow)
	assert.Equal(t, []string{ObligationApproval}, d.Obligations)
}

// The agent baseline forbids ssh.sftp of the real ssh type, under a custom
// permit for agents too; the agent's exec stays as the baseline allows.
func TestAgentBaselineSFTPSSHType(t *testing.T) {
	s := agentSnap()
	r := asAgent(sftpReq("open", "read"), agent1ID, userID)
	d := authorize(t, s, r)
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, "agent:baseline:sftp")

	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID,
		Cedar: `permit (principal is Werbot::Agent, action == Werbot::Action::"ssh.sftp", resource);`}}
	d = authorize(t, s, r)
	assert.False(t, d.Allow, "a custom permit never lifts the baseline")
	assert.Contains(t, d.Reasons, "agent:baseline:sftp")

	exec := agentReq("read")
	exec.Command = "ls"
	assert.True(t, authorize(t, s, exec).Allow, "the agent's exec is untouched")
}

// Custom Cedar reads context.sftp_op; "" on every other action.
func TestSFTPOpContext(t *testing.T) {
	text := `forbid (principal, action == Werbot::Action::"ssh.sftp", resource) when { context.sftp_op == "remove" };`
	require.NoError(t, ValidateCustom(text))
	s := snap()
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: text}}
	d := authorize(t, s, sftpReq("remove", "destructive"))
	assert.False(t, d.Allow)
	assert.Equal(t, []string{"custom:" + customID.String() + ":0"}, d.Reasons)
	assert.True(t, authorize(t, s, sftpReq("open", "read")).Allow)

	anyOp := `forbid (principal, action, resource) when { context.sftp_op != "" };`
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: uuid.NewSHA1(customID, []byte("any")), Cedar: anyOp}}
	assert.True(t, authorize(t, s, execReq("read")).Allow, "an exec has sftp_op \"\"")
	assert.True(t, authorize(t, s, req("10.1.2.3", "DE", "")).Allow, "a connect has sftp_op \"\"")
}
