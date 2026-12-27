package gateway

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

const (
	ourClient = "SSH-2.0-Werbot_connect_test"
	otherTCP  = "tcp of another SSH client"
)

// cutChannel is an SSH channel with a session on it; read ends with the channel.
type cutChannel struct {
	ch     gossh.Channel
	status chan int // the exit status, -1: none
}

func openCut(t *testing.T, c *gossh.Client, typ string, data []byte, requests ...*gossh.Request) cutChannel {
	t.Helper()
	ch, reqs, err := c.OpenChannel(typ, data)
	require.NoError(t, err)
	o := cutChannel{ch, make(chan int, 1)}
	go func() {
		code := -1
		for r := range reqs {
			if r.Type == "exit-status" {
				code = int(r.Payload[3])
			}
		}
		o.status <- code
	}()
	for _, r := range requests {
		ok, err := ch.SendRequest(r.Type, true, r.Payload)
		require.NoError(t, err)
		require.True(t, ok, r.Type)
	}
	return o
}

// read returns what the client gets until the channel closes.
func (o cutChannel) read(t *testing.T) (stdout, stderr string, code int) {
	t.Helper()
	late := time.AfterFunc(5*time.Second, func() {
		t.Error("the channel stays open")
		_ = o.ch.Close()
	})
	defer late.Stop()
	var errOut bytes.Buffer
	copied := make(chan struct{})
	go func() { defer close(copied); _, _ = io.Copy(&errOut, o.ch.Stderr()) }()
	out, _ := io.ReadAll(o.ch)
	<-copied
	return string(out), errOut.String(), <-o.status
}

// cutSessions opens one session of each kind that says why it was cut, by the name of the
// kind. The connectors close the client's side as soon as the session ends.
func cutSessions(t *testing.T) (*sshEnv, map[string]cutChannel) {
	t.Helper()
	withSSHConnector(t, func(ctx context.Context, s *Session) error { _ = block(ctx, s); return nil }) // a cut is no error
	e := newSSHEnv(t, Config{})
	for _, id := range []string{"rpg", "rpre", "rsrv"} {
		e.m[id] = uuid.New()
	}
	s := testSnapshot(t, e.m, sftpSSHPolicies, nil, res{"rsrv", "srv", "ssh"},
		res{"rpg", "pg", "plainstream"}, res{"rpre", "pre", "preconn"})
	s.Resources[1].ConfigJson = []byte(`"10.0.0.5"`)
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(p)

	str := func(v string) []byte { return gossh.Marshal(struct{ V string }{v}) }
	pty := &gossh.Request{Type: "pty-req", Payload: gossh.Marshal(struct {
		Term                    string
		Cols, Rows, Width, High uint32
		Modes                   string
	}{"xterm", 80, 24, 0, 0, ""})}
	target := func(host string) []byte {
		return gossh.Marshal(sshdgram.OpenData{Host: host, Port: 5432, OriginAddr: "127.0.0.1", OriginPort: 40000})
	}
	ours := func(user string) *gossh.Client {
		c, err := e.dialAs(ourClient, user, e.keys["alice"])
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	srv, pg := e.client(t, "alice+srv"), ours("alice+pg")
	open := map[string]cutChannel{
		"terminal": openCut(t, srv, "session", nil, pty, &gossh.Request{Type: "shell"}),
		"command":  openCut(t, srv, "session", nil, &gossh.Request{Type: "exec", Payload: str("sleep 100")}),
		"sftp":     openCut(t, srv, "session", nil, &gossh.Request{Type: "subsystem", Payload: str("sftp")}),
		"tcp":      openCut(t, pg, "direct-tcpip", target("10.0.0.5")),
		"udp":      openCut(t, pg, sshdgram.ChannelType, target("10.0.0.5")),
		"database": openCut(t, ours("alice+pre"), "direct-tcpip", target("db")),
		otherTCP:   openCut(t, e.client(t, "alice+pg"), "direct-tcpip", target("10.0.0.5")),
	}
	_, err = io.WriteString(open["database"].ch, "12345678") // what its PreSession waits for
	require.NoError(t, err)
	_, err = io.ReadFull(open["database"].ch, make([]byte, 8)) // the echo of it
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ids := heartbeatSessionIDs(e.p.active, e.p.spool)
		for _, id := range ids {
			if !bound(e.p.active, uuid.MustParse(id)) {
				return false
			}
		}
		return len(ids) == len(open)
	}, 5*time.Second, 5*time.Millisecond)
	return e, open
}

// Each kind of session that a held server cuts tells its user why: a terminal on its
// screen, any other one on stderr. A forwarded connection of another SSH client stays
// silent, as that may take stderr for data. None of them gets an exit status.
func TestCutSessionReason(t *testing.T) {
	e, open := cutSessions(t)
	e.f.with(func(f *fakeControl) { f.connected, f.held, f.downSince = false, true, time.Now().Add(-2*StaleAfter) })
	e.p.checkStale(time.Now())
	for kind, o := range open {
		out, errOut, code := o.read(t)
		if kind == "terminal" {
			out, errOut = errOut, out
		}
		want := cutLine
		if kind == otherTCP {
			want = ""
		}
		assert.Equal(t, want, errOut, kind)
		assert.Empty(t, out, kind)
		assert.Equal(t, -1, code, kind)
	}
}

// The sessions of a server that is not held end as before, whatever ends them: only a
// terminal is told why, and never of a stale policy.
func TestCutSessionUsual(t *testing.T) {
	for _, reason := range []string{"policy_stale", "access_revoked", "terminated", "gateway_shutdown"} {
		t.Run(reason, func(t *testing.T) {
			e, open := cutSessions(t)
			switch reason {
			case "policy_stale":
				e.f.setPolicy(strictCopy(t, e))
				e.f.with(func(f *fakeControl) { f.connected, f.downSince = false, time.Now().Add(-2*StaleAfter) })
				e.p.checkStale(time.Now())
			case "gateway_shutdown":
				e.p.active.cancelAll(causeShutdown)
			default:
				e.p.active.TerminateAll(endCause(reason))
			}
			for kind, o := range open {
				want := ""
				if kind == "terminal" && reason == "terminated" {
					want = "Session closed: terminated\r\n"
				}
				out, errOut, code := o.read(t)
				assert.Equal(t, want, out, kind)
				assert.Empty(t, errOut, kind)
				assert.Equal(t, -1, code, kind)
			}
		})
	}
}

// strictCopy is a policy of a strict organization: it is only asked for its lock_mode.
func strictCopy(t *testing.T, e *sshEnv) *Policy {
	t.Helper()
	s := testSnapshot(t, e.m, sshPolicies, nil)
	s.Version, s.LockMode = "strict", "strict"
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	return p
}
