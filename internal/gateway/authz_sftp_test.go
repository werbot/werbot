package gateway

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sftpPolicies permit everything and forbid one SFTP operation by name.
const sftpPolicies = `
@id("binding:b") permit (principal, action, resource);
@id("custom:op") forbid (principal, action == Werbot::Action::"ssh.sftp", resource) when { context.sftp_op == "remove" };
@id("custom:any") forbid (principal, action in [Werbot::Action::"ssh.exec", Werbot::Action::"ssh.connect"], resource) when { context.sftp_op != "" };`

// Contract §3.7b: the gateway decides ssh.sftp with context.sftp_op; every
// other request carries sftp_op "".
func TestDecideSFTPOpContext(t *testing.T) {
	m := newIDs("u1", "r1")
	p := compileTest(t, m, sftpPolicies, nil, res{"r1", "r1", "ssh"})
	r, ok := p.Resource("r1")
	require.True(t, ok)
	ip := netip.MustParseAddr("10.1.2.3")
	op := func(name string, classes ...string) AccessRequest {
		return AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: ip, Action: "ssh.sftp", Kind: KindExec,
			Command: name + " /srv/a", Classes: classes, SFTPOp: name}
	}
	assert.Equal(t, Decision{Reasons: []string{"custom:op"}}, p.Decide(op("remove", "destructive")))
	assert.Equal(t, Decision{Allow: true, Reasons: []string{"binding:b"}}, p.Decide(op("open", "read")))

	exec := AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: ip, Action: "ssh.exec", Kind: KindExec, Command: "ls", Classes: []string{"read"}}
	assert.True(t, p.Decide(exec).Allow, "an exec has sftp_op \"\"")
	assert.True(t, p.Decide(AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: ip, Kind: KindExec}).Allow, "a connect has sftp_op \"\"")
}
