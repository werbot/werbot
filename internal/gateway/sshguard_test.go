package gateway

import (
	"encoding/binary"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// guardEnv dials a valid quiet session so a connection exists for the channel/request guards.
func guardEnv(t *testing.T) *sshEnv {
	t.Helper()
	e := newSSHEnv(t, Config{})
	e.m["rquiet"] = uuid.New()
	p, err := CompilePolicy(testSnapshot(t, e.m, sshPolicies, nil, res{"rquiet", "quiet", "quiet"}))
	require.NoError(t, err)
	e.f.setPolicy(p)
	return e
}

// a channel open whose ExtraData exceeds windowMaxOpenData is rejected BEFORE
// any work, for every channel type. A normal open (no ExtraData) still succeeds.
func TestGuardRejectsOversizedChannelOpenData(t *testing.T) {
	c := guardEnv(t).client(t, "alice+quiet")
	_, _, err := c.OpenChannel("session", make([]byte, windowMaxOpenData+1))
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce)
	require.Equal(t, gossh.Prohibited, oce.Reason)

	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err, "a normal open is accepted")
	go gossh.DiscardRequests(reqs)
	_ = ch.Close()
}

// a forwarded host name over 253 bytes is rejected before Open.
func TestGuardRejectsLongHostname(t *testing.T) {
	c := guardEnv(t).client(t, "alice+quiet")
	data := gossh.Marshal(sshdgram.OpenData{Host: strings.Repeat("a", 254), Port: 1, OriginAddr: "127.0.0.1", OriginPort: 1})
	_, _, err := c.OpenChannel("direct-tcpip", data)
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce)
	require.Equal(t, gossh.Prohibited, oce.Reason)
}

// the per-connection channel cap is enforced from the open's ARRIVAL. Opening
// windowMaxChannelsPerConn channels succeeds; the next is rejected until one is released.
func TestGuardChannelCountCap(t *testing.T) {
	c := guardEnv(t).client(t, "alice+quiet")
	var chans []gossh.Channel
	t.Cleanup(func() {
		for _, ch := range chans {
			_ = ch.Close()
		}
	})
	for i := 0; i < windowMaxChannelsPerConn; i++ {
		ch, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err, "open %d within the cap", i)
		go gossh.DiscardRequests(reqs)
		chans = append(chans, ch)
	}
	_, _, err := c.OpenChannel("session", nil)
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce, "the open past the cap is rejected")

	require.NoError(t, chans[0].Close()) // release one slot
	chans = chans[1:]
	require.Eventually(t, func() bool {
		ch, reqs, e := c.OpenChannel("session", nil)
		if e != nil {
			return false
		}
		go gossh.DiscardRequests(reqs)
		chans = append(chans, ch)
		return true
	}, 2*time.Second, 20*time.Millisecond, "a released slot admits a new open")
}

// a global request whose payload exceeds windowMaxOpenData is refused before any
// work; a small payload passes through to the handler.
func TestGuardRejectsOversizedGlobalRequest(t *testing.T) {
	h := &sshHandler{}
	called := false
	g := h.guardRequest(func(ssh.Context, *ssh.Server, *gossh.Request) (bool, []byte) { called = true; return true, nil })

	ok, _ := g(nil, nil, &gossh.Request{Type: tcpipForward, Payload: make([]byte, windowMaxOpenData+1)})
	require.False(t, ok)
	require.False(t, called, "an oversized request never reaches the handler")

	ok, _ = g(nil, nil, &gossh.Request{Type: tcpipForward, Payload: make([]byte, 16)})
	require.True(t, ok)
	require.True(t, called)
}

// a channel request over windowMaxOpenData (4 KiB) is dropped before
// gliderlabs sees it, for every type except exec and env. The oversized pty-req goes first: the
// cap refuses it and gliderlabs never records a PTY, so the small pty-req that follows is still
// handled. Without the cap the oversized pty-req would be accepted and this order would invert.
func TestGuardCapsChannelRequest(t *testing.T) {
	c := guardEnv(t).client(t, "alice+quiet")
	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	t.Cleanup(func() { _ = ch.Close() })

	pty := func(term string) []byte {
		return gossh.Marshal(struct {
			Term                      string
			Cols, Rows, Width, Height uint32
			Modes                     string
		}{Term: term, Cols: 80, Rows: 24})
	}
	ok, err := ch.SendRequest("pty-req", true, pty(strings.Repeat("x", windowMaxOpenData)))
	require.NoError(t, err)
	require.False(t, ok, "a pty-req over 4 KiB is dropped before gliderlabs")

	ok, err = ch.SendRequest("pty-req", true, pty("xterm"))
	require.NoError(t, err)
	require.True(t, ok, "a pty-req within the cap is handled")
}

// ptyRequest is a pty-req that says its terminal name "xterm" has n bytes; rest follows the name.
func ptyRequest(n uint32, rest string) *gossh.Request {
	return &gossh.Request{Type: "pty-req", Payload: append(binary.BigEndian.AppendUint32(nil, n), "xterm"+rest...)}
}

// the length of the terminal name is checked before the library reads it: a name longer than
// the rest of the request is refused, every other request goes on as it came.
func TestGuardChecksPtyNameLength(t *testing.T) {
	const size = "\x00\x00\x00\x78\x00\x00\x00\x28" // 120x40
	for _, n := range []uint32{6, 9, 1 << 16, math.MaxInt32, math.MaxInt32 + 1, math.MaxUint32} {
		req := ptyRequest(n, "")
		require.True(t, new(requestGuard).refuses(req), "%d", n)
		for _, req.Type = range []string{"exec", "env", "signal", "window-change", "subsystem"} {
			require.False(t, new(requestGuard).refuses(req), "%s %d: only a pty-req", req.Type, n)
		}
		req = &gossh.Request{Type: "pty-req", Payload: binary.BigEndian.AppendUint32(nil, n)}
		require.True(t, new(requestGuard).refuses(req), "%d and nothing behind it", n)
	}
	require.True(t, new(requestGuard).refuses(ptyRequest(14, size)), "one more than the rest")
	require.False(t, new(requestGuard).refuses(ptyRequest(13, size)), "exactly the rest")
	for _, req := range []*gossh.Request{ptyRequest(0, ""), ptyRequest(5, ""), ptyRequest(5, size)} {
		require.False(t, new(requestGuard).refuses(req), "%q", req.Payload)
	}
	for n := range 5 { // no length, or an empty name: the library answers it
		require.False(t, new(requestGuard).refuses(&gossh.Request{Type: "pty-req", Payload: make([]byte, n)}), "%d bytes", n)
	}
}

// a client that sends no pixel sizes or no modes gets its PTY; one whose terminal name is
// longer than the request is refused, and its connection goes on.
func TestGuardPtyRequestForms(t *testing.T) {
	c := newSSHEnv(t, Config{}).client(t, "alice+spy")
	const size, pixels, modes = "\x00\x00\x00\x78\x00\x00\x00\x28", "\x00\x00\x00\x00\x00\x00\x00\x00", "\x00\x00\x00\x01\x00"
	for _, tc := range []struct {
		name string
		req  *gossh.Request
		want string // of the session
	}{
		{"whole", ptyRequest(5, size+pixels+modes), `term="xterm" cmd="" win=120x40`},
		{"no modes", ptyRequest(5, size+pixels), `term="xterm" cmd="" win=120x40`},
		{"no pixel sizes", ptyRequest(5, size), `term="xterm" cmd="" win=120x40`},
		{"empty name", &gossh.Request{Type: "pty-req", Payload: []byte("\x00\x00\x00\x00" + size)}, `term="" cmd="" win=120x40`},
		{"name longer than the request", ptyRequest(14, size), `term="" cmd="" win=0x0`},
		{"whole after a refusal", ptyRequest(5, size+pixels+modes), `term="xterm" cmd="" win=120x40`},
	} {
		ch, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err, tc.name)
		go gossh.DiscardRequests(reqs)
		ok, err := ch.SendRequest(tc.req.Type, true, tc.req.Payload)
		require.NoError(t, err, tc.name)
		require.Equal(t, !strings.HasSuffix(tc.want, "win=0x0"), ok, tc.name)
		ok, err = ch.SendRequest("shell", true, nil)
		require.NoError(t, err, tc.name)
		require.True(t, ok, tc.name)
		out, err := io.ReadAll(ch)
		require.NoError(t, err, tc.name)
		require.Contains(t, string(out), tc.want, tc.name)
	}
}

// the environment a session may set is capped by variable count. The variables
// within the cap are accepted; the excess is refused (reply false).
func TestGuardCapsEnvVars(t *testing.T) {
	c := guardEnv(t).client(t, "alice+quiet")
	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	t.Cleanup(func() { _ = ch.Close() })

	envReq := gossh.Marshal(struct{ Name, Value string }{Name: "V", Value: strings.Repeat("x", 8)})
	for i := 0; i < windowMaxEnvVars; i++ {
		ok, err := ch.SendRequest("env", true, envReq)
		require.NoError(t, err)
		require.True(t, ok, "env var %d within the cap is accepted", i)
	}
	ok, err := ch.SendRequest("env", true, envReq)
	require.NoError(t, err)
	require.False(t, ok, "the env var past the cap is refused")
}

// gliderlabs starts the handler of a subsystem by its name alone, also when bytes follow it,
// and startsHandler must agree: such a channel is not over before its handler is.
func TestStartsHandlerOfSubsystem(t *testing.T) {
	withSSHConnector(t, flood)
	e := newSSHEnv(t, Config{})
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sftpSSHPolicies, nil, res{"rflood", "flood", "ssh"}))
	e.serveBudget(t, Config{}, stuckGraceTest, newTestBudget(1<<40))
	c, _ := e.deafClient(t)
	for payload, want := range map[string]bool{
		string(gossh.Marshal(struct{ Name string }{"sftp"})):               true,
		string(gossh.Marshal(struct{ Name, Rest string }{"sftp", "more"})): true,
		string(gossh.Marshal(struct{ Name string }{"scp"})):                false,
		"": false,
	} {
		req := &gossh.Request{Type: "subsystem", Payload: []byte(payload)}
		ch, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		started, err := ch.SendRequest(req.Type, true, req.Payload)
		require.NoError(t, err)
		require.Equal(t, want, started, "%q", payload)
		require.Equal(t, want, startsHandler(req), "%q", payload)
		_ = ch.Close()
	}
}
