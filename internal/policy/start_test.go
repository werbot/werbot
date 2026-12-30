package policy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

// TestAllowsStart: a start is decided by the policy as it is now, each step of it: connect
// with the port, the shell of a terminal, the command. A step that a second factor, an
// approval or the console would allow passes.
func TestAllowsStart(t *testing.T) {
	e := setup(t)
	r, other := e.resource(t, e.org), e.resource(t, e.org)
	e.binds[e.org] = []Binding{{ID: uuid.New(), SubjectType: "user", SubjectID: e.owner, ResourceID: &r, Ports: []connector.PortRange{{Port: 5432}}},
		{ID: uuid.New(), SubjectType: "user", SubjectID: e.owner, ResourceID: &other}}
	allows := func(in SessionStart) bool {
		t.Helper()
		in.UserID, in.IP = e.owner, ip10
		if in.ResourceID == uuid.Nil {
			in.ResourceID = r
		}
		ok, err := e.svc.AllowsStart(e.ctx, e.org, in)
		require.NoError(t, err)
		return ok
	}
	terminal, exec := SessionStart{Kind: connector.KindTerminal}, SessionStart{Kind: connector.KindExec, Command: "rm -rf /"}
	ls, sftp := SessionStart{Kind: connector.KindExec, Command: "ls"}, SessionStart{Kind: connector.KindExec, Command: connector.SFTPCommand}
	inTerminal, stream := SessionStart{Kind: connector.KindTerminal, Command: "rm -rf /"}, SessionStart{Kind: connector.KindStream, Port: 5432}
	all := []SessionStart{terminal, exec, ls, sftp, inTerminal, stream}
	decisions := func() (out []bool) {
		for _, in := range all {
			out = append(out, allows(in))
		}
		return out
	}
	require.Equal(t, []bool{true, true, true, true, true, true}, decisions())
	assert.False(t, allows(SessionStart{Kind: connector.KindStream, Port: 22}), "a port that the binding does not name")
	_, err := e.svc.AllowsStart(e.ctx, e.org, SessionStart{UserID: e.owner, ResourceID: uuid.New(), IP: ip10})
	require.Error(t, err, "an unknown resource")

	everybody, on := Subjects{AllUsers: true}, Selector{ResourceIDs: []uuid.UUID{r}}
	_, err = e.svc.CreateMFARule(e.ctx, e.org, MFARuleInput{Name: "mfa", Subjects: everybody, Selector: on, MaxAge: 60e9, Strength: "any"})
	require.NoError(t, err)
	approval := noRm(r)
	approval.Name, approval.Effect = "ask", "approval"
	_, err = e.svc.CreateCommandRule(e.ctx, e.org, approval)
	require.NoError(t, err)
	console, err := e.svc.CreateTerminalRule(e.ctx, e.org, consoleOnly(r))
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true, true, true, true, true}, decisions(), "what the gateway asks for")

	rule, err := e.svc.CreateCommandRule(e.ctx, e.org, noRm(r))
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, true, true, false, true}, decisions(), "a denied command")
	require.NoError(t, e.svc.DeleteCommandRule(e.ctx, e.org, rule.ID))

	require.NoError(t, e.svc.DeleteTerminalRule(e.ctx, e.org, console.ID))
	noShell := consoleOnly(r)
	noShell.Mode = "deny"
	_, err = e.svc.CreateTerminalRule(e.ctx, e.org, noShell)
	require.NoError(t, err)
	assert.Equal(t, []bool{false, true, true, true, false, true}, decisions(), "no shell")
	assert.True(t, allows(SessionStart{Kind: connector.KindTerminal, ResourceID: other}))

	_, err = e.svc.CreateCustomPolicy(e.ctx, e.org, CustomPolicyInput{Name: "no sftp", Cedar: `forbid (principal, action == Werbot::Action::"ssh.sftp", resource);`, Enabled: true})
	require.NoError(t, err)
	assert.Equal(t, []bool{false, true, true, false, false, true}, decisions(), "no SFTP")
}
